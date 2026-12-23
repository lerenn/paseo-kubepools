package gateway

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
)

func TestPolicyAuthenticatesAndScopesRoutes(t *testing.T) {
	unprivileged := false
	privileged := true
	token := strings.Repeat("X", 43)
	hash := sha256.Sum256([]byte(token))
	cfg := Config{
		Backends: map[string]BackendConfig{
			"standard": {URL: "https://STANDARD.test:443/"},
			"docker":   {URL: "https://docker.test"},
		},
		Pools: map[string]PoolConfig{
			"standard": {Backend: "standard", Pool: "pod", Privileged: &unprivileged},
			"docker":   {Backend: "docker", Pool: "pod-docker", Privileged: &privileged},
		},
		Principals: map[string]PrincipalConfig{
			"daemon": {TokenSHA256: hex.EncodeToString(hash[:]), Pools: []string{"standard"},
				BackendPrincipals: map[string]string{"standard": "agent"}},
		},
	}
	policy, err := NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	principal, authenticated := policy.Authenticate("Bearer " + token)
	if !authenticated || principal.Name != "daemon" {
		t.Fatalf("unexpected principal: %+v", principal)
	}
	if _, ok := policy.Authenticate("Bearer " + strings.Repeat("Y", 43)); ok {
		t.Fatal("foreign token was accepted")
	}
	if _, ok := principal.Route("docker"); ok {
		t.Fatal("principal inherited an ungranted route")
	}
	route, ok := principal.Route("standard")
	if !ok || route.Origin != "https://standard.test" || route.Principal != "agent" || route.Pool != "pod" ||
		route.CAFile != "/credentials/ca.crt" || route.Privileged {
		t.Fatalf("invalid route: %+v", route)
	}
	cfg.Principals["second"] = PrincipalConfig{TokenSHA256: strings.Repeat("a", 64), Pools: []string{"standard"},
		BackendPrincipals: map[string]string{"standard": "agent"}}
	if _, err := NewPolicy(cfg); err == nil {
		t.Fatal("accepted shared backend principal")
	}
}

func TestRouteStateRetainsV0820IdentityAndWireFormat(t *testing.T) {
	key := WorkspaceKey("daemon", "root/<repo>&/雪\u2028\u2029\u0001\\u2028")
	if key != "fa7c1f8c55f383093e81bce04e67ec786a8accb085f836d66405128e20d15e73" {
		t.Fatalf("route key changed: %s", key)
	}
	if path := WorkspacePath(key, "standard"); path != "/v1/sandboxes/gw-8ec677709dc2352ec17833b0ed39028d2276bd6316d8f39916417feb7133a838" {
		t.Fatalf("workspace backend key changed: %s", path)
	}
	s := RouteStore{Directory: t.TempDir()}
	record := Record{Alias: "standard", Backend: "std", Pool: "pod", Origin: "https://standard.test", Principal: "agent"}
	path := filepath.Join(s.Directory, key+".json")
	reference := `{"alias":"standard","backend":"std","profile":"pod","origin":"https://standard.test","privileged":false,"principal":"agent"}`
	if err := os.WriteFile(path, []byte(reference), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load(key); err != nil || got != record {
		t.Fatalf("load Node route = %+v, %v", got, err)
	}
	if err := s.Save(key, record); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != reference {
		t.Fatalf("save route = %s, %v", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("route mode must remain 0600: %v, %v", info, err)
	}
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(reference, `"privileged":false,`, "", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(); err == nil {
		t.Fatal("accepted invalid persisted route")
	}
	if err := s.Save("../other", record); err == nil {
		t.Fatal("allowed non-hash filename")
	}
}

func TestUpstreamKeepsHTTP2DuplexStreamOpen(t *testing.T) {
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			http.Error(w, "HTTP/2 required", http.StatusHTTPVersionNotSupported)
			return
		}
		reader := bufio.NewReader(r.Body)
		w.Header().Set(workspaceAPIHeader, "2")
		w.Header().Set(workspaceAPISupportedHeader, "1, 2")
		for i := 0; i < 2; i++ {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			fmt.Fprint(w, line)
			w.(http.Flusher).Flush()
		}
	}))
	backend.EnableHTTP2 = true
	backend.StartTLS()
	defer backend.Close()
	roots := x509.NewCertPool()
	roots.AddCert(backend.Certificate())
	transport := newUpstreamTransport(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, backend.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.WriteString(writer, "first\n") }()
	resp, err := doUpstream(transport, req, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if !controllerSupportsAPI(resp) {
		t.Fatal("failed to negotiate level 2")
	}
	stream := bufio.NewReader(resp.Body)
	if got, err := stream.ReadString('\n'); got != "first\n" || err != nil {
		t.Fatalf("first response: %q, %v", got, err)
	}
	go func() {
		_, _ = io.WriteString(writer, "second\n")
		_ = writer.Close()
	}()
	if got, err := stream.ReadString('\n'); got != "second\n" || err != nil {
		t.Fatalf("second response: %q, %v", got, err)
	}
}

type backendFunc func(context.Context, Route, string, string, io.Reader, string) (*http.Response, error)

func (fn backendFunc) RoundTrip(ctx context.Context, route Route, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	return fn(ctx, route, method, path, body, contentType)
}

type testLeader struct {
	active atomic.Int64
}

func (l *testLeader) Accepting() bool { return true }
func (l *testLeader) EnterMutation(context.Context) (func(), bool) {
	l.active.Add(1)
	return func() { l.active.Add(-1) }, true
}

func TestGatewayPreservesWorkspaceRouteAndReleasesPermitAtExecAttach(t *testing.T) {
	const launchID = "8aa49f2f-5cd9-4c30-94c8-eebcb0228482"
	token := strings.Repeat("X", 43)
	hash := sha256.Sum256([]byte(token))
	unprivileged := false
	policy, err := NewPolicy(Config{
		Backends: map[string]BackendConfig{"standard": {URL: "https://standard.test"}},
		Pools:    map[string]PoolConfig{"standard": {Backend: "standard", Pool: "pod", Privileged: &unprivileged}},
		Principals: map[string]PrincipalConfig{"daemon": {TokenSHA256: hex.EncodeToString(hash[:]), Pools: []string{"standard"},
			BackendPrincipals: map[string]string{"standard": "agent"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := RouteStore{Directory: t.TempDir()}
	key := WorkspaceKey("daemon", "repo/feature")
	leadership := &testLeader{}
	execReader, execWriter := io.Pipe()
	defer execWriter.Close()
	calls := make(chan string, 20)
	pending := make(chan struct{})
	attach := make(chan struct{})
	var rejectExec atomic.Bool
	execIDs := make(chan string, 2)
	upstream := backendFunc(func(ctx context.Context, route Route, method, path string, input io.Reader, contentType string) (*http.Response, error) {
		headers := make(http.Header)
		lifecycle.Forward(ctx, headers)
		identity := lifecycle.Incoming(headers)
		wantTarget := ""
		if method == http.MethodPut && path == WorkspacePath(key, "standard") {
			wantTarget = strings.TrimPrefix(path, "/v1/sandboxes/")
		}
		if route.parkingTarget != wantTarget {
			t.Errorf("parking target on %s %s: got %q, want %q", method, path, route.parkingTarget, wantTarget)
		}
		calls <- method + " " + path
		result := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
		switch path {
		case "/v1/profiles":
			result.Body = io.NopCloser(strings.NewReader(`{"profiles":[{"id":"pod","privileged":false,"label":"Pod"}]}`))
		case WorkspacePath(key, "standard"):
			if method == http.MethodPut {
				if identity.WorkspaceKey != lifecycle.WorkspaceKey("repo/feature") || identity.LaunchID != launchID {
					t.Errorf("missing Gateway launch correlation: %+v", identity)
				}
				if stored, err := store.Load(key); err != nil || stored != route.Record {
					t.Errorf("route was not committed before create: %+v, %v", stored, err)
				}
				data, _ := io.ReadAll(input)
				if strings.Contains(string(data), "untrustedField") || strings.Contains(string(data), "launchId") || !strings.Contains(string(data), `"profile":"pod"`) {
					t.Errorf("unexpected backend payload: %s", data)
				}
			}
			result.Body = io.NopCloser(strings.NewReader(`{"sandbox":{"profile":"pod"}}`))
		case WorkspacePath(key, "standard") + "/exec":
			if contentType != "application/octet-stream" || route.Principal != "agent" {
				t.Errorf("unexpected exec route: %+v", route)
			}
			if identity.WorkspaceKey != lifecycle.WorkspaceKey("repo/feature") || identity.ExecID == "" || identity.LaunchID != "" {
				t.Errorf("wrong Gateway exec correlation: %+v", identity)
			}
			execIDs <- identity.ExecID
			if rejectExec.Load() {
				return nil, fmt.Errorf("test dial failure")
			}
			close(pending)
			<-attach
			result.Body = execReader
			result.Header.Set("Content-Type", "application/octet-stream")
		default:
			return nil, fmt.Errorf("unexpected route: %s", path)
		}
		return result, nil
	})
	g := NewGateway(policy, store, upstream, leadership)
	server := httptest.NewUnstartedServer(g)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second
	makeRequest := func(method, path, body string) *http.Request {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}

	launch := makeRequest(http.MethodPut, "/v1/gateway/sandboxes/repo%2Ffeature", `{"profile":"standard","root":"/repo","untrustedField":"no","launchId":"`+launchID+`"}`)
	launch.Header.Set(lifecycle.WorkspaceHeader, lifecycle.WorkspaceKey("forged"))
	launch.Header.Set("X-Paseo-Parking-Target", "forged")
	resp, err := client.Do(launch)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"profile":"standard"`) {
		t.Fatalf("launch = %d, %s", resp.StatusCode, data)
	}

	checkExecStatus := func(want int, draining bool) {
		t.Helper()
		request := makeRequest(http.MethodGet, "/v1/gateway/exec-status", "")
		var reused atomic.Bool
		request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
		}))
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		status := struct {
			Open     *int `json:"openExecStreams"`
			Draining bool `json:"draining"`
		}{}
		err = json.NewDecoder(response.Body).Decode(&status)
		if err != nil || response.StatusCode != http.StatusOK || response.ProtoMajor != 2 || !reused.Load() ||
			status.Open == nil || *status.Open != want || status.Draining != draining {
			t.Fatalf("exec status = %+v, HTTP %d, reused=%t, err=%v; want count %d draining %t",
				status, response.StatusCode, reused.Load(), err, want, draining)
		}
	}
	checkExecStatus(0, false)
	unauthenticated := makeRequest(http.MethodGet, "/v1/exec-status", "")
	unauthenticated.Header.Del("Authorization")
	denied, err := client.Do(unauthenticated)
	if err != nil {
		t.Fatal(err)
	}
	denied.Body.Close()
	if denied.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", denied.StatusCode)
	}
	rejectExec.Store(true)
	failed, err := client.Do(makeRequest(http.MethodPost, "/v1/sandboxes/repo%2Ffeature/exec", ""))
	if err != nil {
		t.Fatal(err)
	}
	failed.Body.Close()
	if failed.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failed exec status = %d", failed.StatusCode)
	}
	checkExecStatus(0, false)
	rejectExec.Store(false)

	execRequest := makeRequest(http.MethodPost, "/v1/sandboxes/repo%2Ffeature/exec", "")
	execRequest.Header.Set("X-Paseo-Sandbox-Profile", "standard")
	execResult := make(chan struct {
		response *http.Response
		err      error
	}, 1)
	go func() {
		response, err := client.Do(execRequest)
		execResult <- struct {
			response *http.Response
			err      error
		}{response, err}
	}()
	select {
	case <-pending:
		if first, second := <-execIDs, <-execIDs; first == second {
			t.Error("Gateway reused an exec ID after failure")
		}
	case <-time.After(client.Timeout):
		close(attach)
		t.Fatal("exec did not reach the pending relay")
	}
	func() {
		defer close(attach)
		checkExecStatus(1, false)
	}()
	result := <-execResult
	resp, err = result.response, result.err
	if err != nil {
		t.Fatal(err)
	}
	checkExecStatus(1, false)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exec attach = %d", resp.StatusCode)
	}

	// The same workspace stays accessible while its exec stream is open.
	status, err := client.Do(makeRequest(http.MethodGet, "/v1/sandboxes/repo%2Ffeature", ""))
	if err != nil {
		t.Fatal(err)
	}
	status.Body.Close()
	if status.StatusCode != http.StatusOK || leadership.active.Load() != 0 {
		t.Fatal("attached exec retained an ownership permit")
	}

	g.BeginDrain()
	checkExecStatus(1, true)
	refused, err := client.Do(makeRequest(http.MethodGet, "/v1/profiles", ""))
	if err != nil {
		t.Fatal(err)
	}
	refused.Body.Close()
	if refused.StatusCode != http.StatusServiceUnavailable || refused.Header.Get(rolloutRetryHeader) != "1" {
		t.Fatal("draining Gateway started new request work")
	}
	go func() { _, _ = io.WriteString(execWriter, "stream survives"); _ = execWriter.Close() }()
	data, err = io.ReadAll(resp.Body)
	if err != nil || string(data) != "stream survives" {
		t.Fatalf("exec interrupted by drain: %q, %v", data, err)
	}
	checkExecStatus(0, true)
}

func TestGatewayRejectsIncompatibleVersionBeforeAccess(t *testing.T) {
	g := NewGateway(nil, RouteStore{}, nil, nil)
	req := httptest.NewRequest(http.MethodPut, "/v1/sandboxes/w", strings.NewReader("{}"))
	req.Header.Set(workspaceAPIHeader, "1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"supported":[2]`) {
		t.Fatalf("wire version refusal = %d %s", w.Code, w.Body.String())
	}
}

func TestServerKeepsLastTLSRevisionWhenReloadFails(t *testing.T) {
	previous := tls.Certificate{Certificate: [][]byte{[]byte("previous")}}
	s := &Server{}
	s.cert.Store(&previous)
	s.load = func() (tls.Certificate, error) {
		return tls.Certificate{}, fmt.Errorf("projected certificate is malformed")
	}
	if err := s.reload(); err == nil || s.cert.Load() != &previous {
		t.Fatal("invalid reload discarded the last usable certificate")
	}
	s.load = func() (tls.Certificate, error) {
		return tls.Certificate{Certificate: [][]byte{[]byte("new")}}, nil
	}
	if err := s.reload(); err != nil || string(s.cert.Load().Certificate[0]) != "new" {
		t.Fatal("valid reload did not replace the serving certificate")
	}
}

func TestExecResponseDeadlineStartsBeforeUploadCompletes(t *testing.T) {
	requestStarted := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var input [1]byte
		if _, err := io.ReadFull(r.Body, input[:]); err != nil {
			return
		}
		close(requestStarted)
		<-r.Context().Done()
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := newUpstreamTransport(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
	input, writeInput := io.Pipe()
	defer writeInput.Close()
	req, err := http.NewRequest(http.MethodPost, server.URL, input)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { _, err := doUpstream(transport, req, 300*time.Millisecond); finished <- err }()
	go func() { _, _ = io.WriteString(writeInput, "x") }()
	select {
	case <-requestStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("local HTTP/2 request never started")
	}
	select {
	case err := <-finished:
		if err == nil || !strings.Contains(err.Error(), "response timed out") {
			t.Fatalf("expected header deadline, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("response timeout did not apply while exec stdin remained open")
	}
}

func TestOriginRetainsStoredV0820Spelling(t *testing.T) {
	cases := map[string]string{
		"https://example.test:0443":        "https://example.test",
		"https://[0:0:0:0:0:0:0:1]:8443":   "https://[::1]:8443",
		"https://[::ffff:192.0.2.1]:08443": "https://[::ffff:c000:201]:8443",
	}
	for input, expected := range cases {
		got, err := canonicalHTTPSOrigin(input)
		if err != nil || got != expected {
			t.Errorf("%s: got %q, %v; v0.8.20 stored origin %q", input, got, err, expected)
		}
	}
}

func TestWarmPoolForwardsSurgeTargetAndLargeMountPlans(t *testing.T) {
	route := Route{Record: Record{Alias: "standard", Pool: "pod"}}
	principal := Principal{routes: map[string]Route{"standard": route}}
	var forwarded jsonObject
	g := &Gateway{upstream: backendFunc(func(_ context.Context, got Route, method, path string, body io.Reader, _ string) (*http.Response, error) {
		if got != route || method != http.MethodPut || path != "/v1/warm-pool" {
			t.Fatalf("unexpected warm pool route: %+v %s %s", got, method, path)
		}
		if err := json.NewDecoder(body).Decode(&forwarded); err != nil {
			t.Fatal(err)
		}
		headers := http.Header{}
		headers.Set(workspaceAPIHeader, "2")
		headers.Set(workspaceAPISupportedHeader, "1, 2")
		return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(`{"reservations":[]}`))}, nil
	})}
	// The exact plan is validated by the controller. Exercise a publish that
	// can no longer fit in the single workspace request budget.
	var plans []string
	for i := range 4 {
		var modules []string
		for j := range 46 {
			modules = append(modules, fmt.Sprintf(`{"module":"%s%d","admin":"%032x"}`, strings.Repeat("repository/", 14), j, j))
		}
		plans = append(plans, fmt.Sprintf(`{"id":"%032x","submodules":[%s],"retireFor":"%032x"}`, i, strings.Join(modules, ","), i+4))
	}
	reservations := "[" + strings.Join(plans, ",") + "]"
	req := httptest.NewRequest(http.MethodPut, "/v1/warm-pool", strings.NewReader(
		`{"profile":"standard","standbyTarget":2,"unexpected":true,"reservations":`+reservations+`}`))
	req.Header.Set("X-Paseo-Parking-Target", "forged")
	resp := httptest.NewRecorder()
	if err := g.warmPool(resp, req, principal); err != nil || resp.Code != http.StatusOK {
		t.Fatalf("publish status %d, error %v", resp.Code, err)
	}
	if string(forwarded["standbyTarget"]) != "2" || string(forwarded["profile"]) != `"pod"` ||
		string(forwarded["reservations"]) != reservations || forwarded["unexpected"] != nil {
		t.Fatalf("surge publish was filtered incorrectly: target %s, pool %s, reservations length %d",
			forwarded["standbyTarget"], forwarded["profile"], len(forwarded["reservations"]))
	}
}

func TestPortForwardUsesCredentialScopedWorkspaceRoute(t *testing.T) {
	first := strings.Repeat("X", 43)
	second := strings.Repeat("Y", 43)
	hash := func(token string) string {
		sum := sha256.Sum256([]byte(token))
		return hex.EncodeToString(sum[:])
	}
	unprivileged := false
	policy, err := NewPolicy(Config{
		Backends: map[string]BackendConfig{"standard": {URL: "https://standard.test"}},
		Pools:    map[string]PoolConfig{"standard": {Backend: "standard", Pool: "pod", Privileged: &unprivileged}},
		Principals: map[string]PrincipalConfig{
			"first":  {TokenSHA256: hash(first), Pools: []string{"standard"}, BackendPrincipals: map[string]string{"standard": "agent"}},
			"second": {TokenSHA256: hash(second), Pools: []string{"standard"}, BackendPrincipals: map[string]string{"standard": "agent-second"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := RouteStore{Directory: t.TempDir()}
	workspace := "team/workspace"
	key := WorkspaceKey("first", workspace)
	principal, _ := policy.Authenticate("Bearer " + first)
	route, _ := principal.Route("standard")
	if err := store.Save(key, route.Record); err != nil {
		t.Fatal(err)
	}
	upstream := backendFunc(func(_ context.Context, route Route, method, path string, input io.Reader, contentType string) (*http.Response, error) {
		result := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
		switch path {
		case "/v1/profiles":
			result.Body = io.NopCloser(strings.NewReader(`{"profiles":[{"id":"pod","privileged":false,"label":"Pod"}]}`))
		case WorkspacePath(key, "standard") + "/port-forward/3000":
			body, err := io.ReadAll(input)
			if err != nil || string(body) != "request" || method != http.MethodPost ||
				contentType != "application/octet-stream" || route.Principal != "agent" {
				t.Errorf("unexpected upstream stream %s %s %q %v", method, path, body, err)
			}
			result.Body = io.NopCloser(strings.NewReader("pod response"))
			result.Header.Set("Content-Type", contentType)
		default:
			t.Errorf("unexpected route %s %s", method, path)
			return nil, fmt.Errorf("unexpected route")
		}
		return result, nil
	})
	g := NewGateway(policy, store, upstream, nil)
	for _, tc := range []struct {
		token, pool string
		want        int
	}{
		{first, "standard", http.StatusOK},
		{second, "standard", http.StatusConflict},
		{first, "wrong", http.StatusConflict},
		{"", "standard", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/gateway/sandboxes/team%2Fworkspace/port-forward/3000", strings.NewReader("request"))
		req.ProtoMajor = 2
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set("X-Paseo-Sandbox-Profile", tc.pool)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != tc.want || tc.want == http.StatusOK && w.Body.String() != "pod response" {
			t.Errorf("status = %d, want %d, body = %q", w.Code, tc.want, w.Body.String())
		}
	}
}
