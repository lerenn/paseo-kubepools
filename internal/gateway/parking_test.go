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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/parking"
)

func TestManualParkingRoute(t *testing.T) {
	token := strings.Repeat("Z", 48)
	hash := sha256.Sum256([]byte(token))
	privileged := false
	front := PrincipalConfig{TokenSHA256: hex.EncodeToString(hash[:]), Pools: []string{"standard"}, BackendPrincipals: map[string]string{"pool": "worker"}}
	config := Config{Backends: map[string]BackendConfig{"pool": {URL: "https://pool.example.test"}}, Pools: map[string]PoolConfig{"standard": {Backend: "pool", Pool: "small", Privileged: &privileged}}, Principals: map[string]PrincipalConfig{"client": front}}
	store := RouteStore{Directory: t.TempDir()}
	key := WorkspaceKey("client", "sample")
	mapped := strings.TrimPrefix(WorkspacePath(key, "standard"), "/v1/sandboxes/")
	var calls, posts int
	var mode string
	var optIn, forwarded bool
	backend := backendFunc(func(ctx context.Context, r Route, method, path string, body io.Reader, ct string) (*http.Response, error) {
		calls++
		if r.Principal != "worker" || r.Alias != "standard" && !(r.Alias == "other" && path == "/v1/profiles") || r.Pool != "small" {
			t.Fatal("wrong route")
		}
		resp := &http.Response{StatusCode: 200, Header: make(http.Header)}
		resp.Header.Set(workspaceAPIHeader, "2")
		resp.Header.Set("Content-Type", "application/json")
		if path == "/v1/profiles" && method == "GET" {
			if mode == "unavailable" {
				return nil, errors.New("unavailable")
			}
			resp.Body = io.NopCloser(strings.NewReader(`{"profiles":[{"id":"small","label":"Small","privileged":false}]}`))
			return resp, nil
		}
		posts++
		forwarded = r.parkingAvailability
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
		case "retired":
			result = data.Held("no_active_instance")
		case "not_enrolled", "no_route":
			result = data.Held(mode)
		case "held":
			result = data.Held("authority_unavailable")
		case "lost":
			return nil, errors.New("response lost")
		case "mismatch":
			result.WorkspaceID = "other"
		case "retry":
			resp.Header.Set(rolloutRetryHeader, "1")
		case "no API":
			resp.Header.Del(workspaceAPIHeader)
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
		req.Header.Set(workspaceAPIHeader, "2")
		req.Header.Set("Content-Type", "application/json")
		if optIn {
			req.Header.Set(parking.AvailabilityHeader, "1")
		}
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
	// With no enrollments the endpoint stays closed to legacy readers,
	// history and mutations. Only a granted, paired current query opts in.
	optIn = true
	paired := `{"workspaceId":"sample","expectedProfile":"standard","expectedPrivileged":false}`
	call("status", query, 404)
	call("status", strings.Replace(paired, "}", `,"operationId":"first"}`, 1), 404)
	for _, action := range []string{"park", "requeue"} {
		call(action, strings.Replace(paired, "}", `,"operationId":"first","expectedRevision":"`+strings.Repeat("a", 64)+`"}`, 1), 404)
	}
	if got := call("status", strings.Replace(paired, "false", "true", 1), 200); got.HoldReason != "gateway_unavailable" || calls != 0 {
		t.Fatal(got)
	}
	if got := call("status", paired, 200); got != (parking.Request{WorkspaceID: "sample"}).Held("not_enrolled") || posts != 0 || calls != 1 {
		t.Fatal(got)
	}
	calls = 0
	optIn = false
	call("status", paired, 404)
	front.ManualParking = map[string]string{"sample": "other"}
	config.Principals["client"] = front
	if _, err := NewPolicy(config); err == nil {
		t.Fatal("ungranted pool")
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
	// A fresh installation can have a valid enrollment before the first
	// launch. Only the exact, opted-in current observation may report it.
	if got := call("status", paired, 200); got.HoldReason != "gateway_unavailable" {
		t.Fatal(got)
	}
	optIn = true
	if got := call("status", paired, 200); got != (parking.Request{WorkspaceID: "sample"}).Held("no_route") || calls != 1 || posts != 0 {
		t.Fatal(got)
	}
	if entries, err := os.ReadDir(store.Directory); err != nil || len(entries) != 0 {
		t.Fatal("observation changed the route store", err)
	}
	for _, body := range []string{query, strings.Replace(paired, "false", "true", 1), strings.Replace(paired, "standard", "other", 1)} {
		if got := call("status", body, 200); got.HoldReason != "gateway_unavailable" {
			t.Fatal(got)
		}
	}
	historical := strings.Replace(paired, "}", `,"operationId":"first"}`, 1)
	if got := call("status", historical, 200); got.State != "unknown" {
		t.Fatal(got)
	}
	for _, action := range []string{"park", "requeue"} {
		change := strings.Replace(historical, "}", `,"expectedRevision":"`+strings.Repeat("a", 64)+`"}`, 1)
		if got := call(action, change, 200); got.HoldReason != "gateway_unavailable" {
			t.Fatal(got)
		}
	}
	if calls != 1 {
		t.Fatal("unexpected backend request")
	}
	refuse := func() {
		t.Helper()
		if got := call("status", paired, 200); got.HoldReason != "gateway_unavailable" || posts != 0 {
			t.Fatal(got)
		}
	}
	mode = "unavailable"
	refuse()
	mode = ""
	original := store.Directory
	moved := filepath.Join(t.TempDir(), "saved")
	if err := os.Rename(original, moved); err != nil {
		t.Fatal(err)
	}
	refuse() // missing parent
	if err := os.Mkdir(original, 0700); err != nil {
		t.Fatal(err)
	}
	refuse() // replacement directory
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, original); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(original, key+".json")
	if err := os.Symlink("missing", file); err != nil {
		t.Fatal(err)
	}
	refuse()
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	refuse()
	stale := route.Record
	stale.Privileged = true
	if err := store.Save(key, stale); err != nil {
		t.Fatal(err)
	}
	refuse()
	optIn = false
	calls = 0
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
	// Two granted aliases can even share a backend pool. Check the
	// assignment against the enrollment, including while the Pod is absent.
	elevated := true
	config.Pools["other"] = PoolConfig{Backend: "pool", Pool: "small", Privileged: &privileged}
	config.Pools["elevated"] = PoolConfig{Backend: "pool", Pool: "large", Privileged: &elevated}
	front.Pools = []string{"standard", "other", "elevated"}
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
	missing := assigned(`{"workspaceId":"different"}`, exact)
	if got := call("status", missing, 200); got.HoldReason != "gateway_unavailable" {
		t.Fatal(got)
	}
	optIn = true
	beforeDetails := posts
	if err := store.Save(WorkspaceKey("client", "different"), route.Record); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"different", "another"} {
		q := parking.Request{WorkspaceID: id}
		for _, fields := range []string{exact, `"expectedProfile":"other","expectedPrivileged":false`} {
			if got := call("status", assigned(`{"workspaceId":"`+id+`"}`, fields), 200); got != q.Held("not_enrolled") || posts != beforeDetails {
				t.Fatal(got)
			}
		}
	}
	for _, fields := range []string{`"expectedProfile":"standard","expectedPrivileged":true`, `"expectedProfile":"unknown","expectedPrivileged":false`} {
		if got := call("status", assigned(`{"workspaceId":"different"}`, fields), 200); got.HoldReason != "gateway_unavailable" || posts != beforeDetails {
			t.Fatal(got)
		}
	}
	if got := call("status", assigned(query, exact), 200); !forwarded || !got.CanRequeue {
		t.Fatal("old controller response rejected")
	}
	mode = "retired"
	if got := call("status", assigned(query, exact), 200); !forwarded || got.HoldReason != "no_active_instance" {
		t.Fatal(got)
	}
	if got := call("status", query, 200); forwarded || got.HoldReason != "gateway_unavailable" {
		t.Fatal("unconditional query negotiated details")
	}
	for _, reason := range []string{"not_enrolled", "no_route"} {
		mode = reason
		if got := call("status", assigned(query, exact), 200); got.HoldReason != "gateway_unavailable" {
			t.Fatal("backend claimed knowledge of Gateway state")
		}
	}
	mode = ""
	for action, body := range map[string]string{"park": park, "status": history, "requeue": back} {
		call(action, assigned(body, exact), 200)
		if forwarded {
			t.Fatal("availability header forwarded on history or change")
		}
	}
	optIn = false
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
