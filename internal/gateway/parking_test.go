package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

func TestManualParkingRoute(t *testing.T) {
	token := strings.Repeat("Z", 48)
	hash := sha256.Sum256([]byte(token))
	privileged := false
	front := PrincipalConfig{TokenSHA256: hex.EncodeToString(hash[:]), Profiles: []string{"standard"}, BackendPrincipals: map[string]string{"pool": "worker"}}
	config := Config{Backends: map[string]BackendConfig{"pool": {URL: "https://pool.example.test"}}, Profiles: map[string]ProfileConfig{"standard": {Backend: "pool", Profile: "small", Privileged: &privileged}}, Principals: map[string]PrincipalConfig{"client": front}}
	store := RouteStore{Directory: t.TempDir()}
	key := WorkspaceKey("client", "sample")
	mapped := strings.TrimPrefix(SandboxPath(key, "standard"), "/v1/sandboxes/")
	var calls, posts int
	var mode string
	backend := backendFunc(func(ctx context.Context, r Route, method, path string, body io.Reader, ct string) (*http.Response, error) {
		calls++
		if r.Principal != "worker" || r.Alias != "standard" || r.Profile != "small" {
			t.Fatal("wrong route")
		}
		resp := &http.Response{StatusCode: 200, Header: make(http.Header)}
		resp.Header.Set(sandboxAPIHeader, "2")
		resp.Header.Set("Content-Type", "application/json")
		if path == "/v1/profiles" && method == "GET" {
			resp.Body = io.NopCloser(strings.NewReader(`{"profiles":[{"id":"small","label":"Small","privileged":false}]}`))
			return resp, nil
		}
		posts++
		action := strings.TrimPrefix(path, "/v1/parking/")
		data, ok := parking.ParseRequest(body, action)
		if !ok || method != "POST" || data.WorkspaceID != mapped || ct != "application/json" || path != "/v1/parking/"+action {
			t.Fatal("unexpected forwarding")
		}
		result := parking.Result{State: "parked", WorkspaceID: mapped, OperationID: "first", Revision: strings.Repeat("b", 64)}
		if action == "status" && data.OperationID == "" {
			result.CanRequeue = true
		}
		if action == "requeue" {
			result.OperationID = "second"
			result.State = "queued"
			result.Revision = strings.Repeat("c", 64)
		}
		switch mode {
		case "held":
			result = data.Held("authority_unavailable")
		case "lost":
			return nil, errors.New("response lost")
		case "mismatch":
			result.WorkspaceID = "other"
		case "retry":
			resp.Header.Set(rolloutRetryHeader, "1")
		case "no API":
			resp.Header.Del(sandboxAPIHeader)
		case "wrong operation":
			result.OperationID = "wrong"
		case "stale":
			result.Revision = data.ExpectedRevision
		case "wrong phase":
			result.State = "restoring"
		case "permission":
			result.CanRequeue = true
		}
		b, _ := json.Marshal(result)
		resp.Body = io.NopCloser(strings.NewReader(string(b)))
		return resp, nil
	})
	leader := &testLeader{}
	makeGateway := func() *Gateway {
		policy, err := NewPolicy(config)
		if err != nil {
			t.Fatal(err)
		}
		return NewGateway(policy, store, backend, leader)
	}
	g := makeGateway()
	call := func(action, input string, code int) parking.Result {
		req := httptest.NewRequest("POST", "/v1/gateway/parking/"+action, strings.NewReader(input))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(sandboxAPIHeader, "2")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != code || leader.active.Load() != 0 || w.Header().Get(rolloutRetryHeader) != "" {
			t.Fatalf("HTTP %d", w.Code)
		}
		var result parking.Result
		if code == 200 && json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal("missing response")
		}
		return result
	}
	query := `{"workspaceId":"sample"}`
	call("status", query, 404)
	front.ManualParking = map[string]string{"sample": "other"}
	config.Principals["client"] = front
	if _, err := NewPolicy(config); err == nil {
		t.Fatal("ungranted profile")
	}
	front.ManualParking["sample"] = "standard"
	g = makeGateway()
	call("park", `{"workspaceId":"sample","privileged":true}`, 400)
	call("status", `{"workspaceId":"sample","backend":"elsewhere"}`, 400)
	if result := call("status", query, 200); result.State != "held" || calls != 0 {
		t.Fatal(result)
	}
	principal, _ := g.policy.Authenticate("Bearer " + token)
	route, _ := principal.Route("standard")
	stale := route.Record
	stale.Privileged = true
	if err := store.Save(key, stale); err != nil {
		t.Fatal(err)
	}
	if result := call("status", query, 200); result.State != "held" || calls != 0 {
		t.Fatal(result)
	}
	if err := store.Save(key, route.Record); err != nil {
		t.Fatal(err)
	}
	if result := call("status", `{"workspaceId":"different"}`, 200); result.State != "held" || calls != 0 {
		t.Fatal(result)
	}
	if result := call("status", query, 200); result.WorkspaceID != "sample" || !result.CanRequeue {
		t.Fatal(result)
	}
	if result := call("status", `{"workspaceId":"sample","operationId":"first"}`, 200); result.State != "parked" || result.CanRequeue {
		t.Fatal(result)
	}
	park := `{"workspaceId":"sample","operationId":"first","expectedRevision":"` + strings.Repeat("a", 64) + `"}`
	if got := call("park", park, 200); got.State != "parked" || got.CanRequeue {
		t.Fatal(got)
	}
	back := `{"workspaceId":"sample","operationId":"second","expectedRevision":"` + strings.Repeat("b", 64) + `"}`
	if got := call("requeue", back, 200); got.State != "queued" || got.OperationID != "second" {
		t.Fatal(got)
	}
	// Two granted aliases can even share a backend profile. Check the
	// assignment against the enrollment, including while the Pod is absent.
	elevated := true
	config.Profiles["other"] = ProfileConfig{Backend: "pool", Profile: "small", Privileged: &privileged}
	config.Profiles["elevated"] = ProfileConfig{Backend: "pool", Profile: "large", Privileged: &elevated}
	front.Profiles = []string{"standard", "other", "elevated"}
	config.Principals["client"] = front
	g = makeGateway()
	assigned := func(body, fields string) string { return strings.TrimSuffix(body, "}") + "," + fields + "}" }
	exact := `"expectedProfile":"standard","expectedPrivileged":false`
	if result := call("status", assigned(query, exact), 200); !result.CanRequeue {
		t.Fatal(result)
	}
	if result := call("park", assigned(park, exact), 200); result.State != "parked" {
		t.Fatal(result)
	}
	history := `{"workspaceId":"sample","operationId":"first"}`
	if result := call("status", assigned(history, exact), 200); result.State != "parked" || result.CanRequeue {
		t.Fatal(result)
	}
	if result := call("requeue", assigned(back, exact), 200); result.State != "queued" {
		t.Fatal(result)
	}
	if _, ok := parking.ParseRequest(strings.NewReader(assigned(park, exact)), "park"); ok {
		t.Fatal("unextended parser accepted a conditional write")
	}
	start := calls
	for _, fields := range []string{
		`"expectedProfile":"standard"`, `"expectedPrivileged":false`,
		`"expectedProfile":"","expectedPrivileged":false`, `"expectedProfile":"Invalid","expectedPrivileged":false`,
		`"expectedProfile":"standard","expectedPrivileged":"false"`, `"expectedProfile":"standard","expectedPrivileged":null`,
		exact + `,"expectedProfile":"standard"`, exact + `,"expectedPrivileged":true`, `"expectedProfile":null,"expectedPrivileged":false`,
	} {
		call("park", assigned(park, fields), 400)
	}
	for _, fields := range []string{
		`"expectedProfile":"other","expectedPrivileged":false`,
		`"expectedProfile":"standard","expectedPrivileged":true`,
		`"expectedProfile":"elevated","expectedPrivileged":true`,
	} {
		for action, body := range map[string]string{"park": park, "status": query, "requeue": back} {
			if result := call(action, assigned(body, fields), 200); result.State != "held" {
				t.Fatal(result)
			}
		}
		if result := call("status", assigned(history, fields), 200); result.State != "unknown" {
			t.Fatal(result)
		}
	}
	front.ManualParking["sample"] = "elevated"
	g = makeGateway()
	approved, _ := g.policy.Authenticate("Bearer " + token)
	elevatedRoute, _ := approved.Route("elevated")
	if err := store.Save(key, elevatedRoute.Record); err != nil {
		t.Fatal(err)
	}
	if got := call("requeue", assigned(back, exact), 200); got.State != "held" || calls != start {
		t.Fatal("mismatched assignment reached backend")
	}
	front.ManualParking["sample"] = "standard"
	g = makeGateway()
	if err := store.Save(key, route.Record); err != nil {
		t.Fatal(err)
	}
	mode = "held"
	if got := call("status", `{"workspaceId":"sample","operationId":"first"}`, 200); got.State != "unknown" || got.OperationID != "first" {
		t.Fatal("held cannot resolve operation history", got)
	}
	if got := call("park", park, 200); got.State != "held" {
		t.Fatal("expected a refusal for a change", got)
	}
	for _, m := range []string{"lost", "mismatch", "no API", "wrong operation", "retry", "stale", "wrong phase", "permission"} {
		mode = m
		before := posts
		if got := call("park", park, 200); got.State != "unknown" || got.OperationID != "first" || posts != before+1 {
			t.Fatal(m, got)
		}
	}
	before := calls
	g.BeginDrain()
	call("park", park, http.StatusServiceUnavailable)
	call("requeue", back, http.StatusServiceUnavailable)
	call("status", query, http.StatusServiceUnavailable)
	if calls != before {
		t.Fatal("forwarded while draining")
	}
	if loaded, err := store.Load(key); err != nil || loaded != route.Record {
		t.Fatal("route changed")
	}
}
