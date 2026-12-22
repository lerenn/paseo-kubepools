package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

func TestGatewayPodInventoryScopesBackendPools(t *testing.T) {
	for _, prefix := range []string{"workspace-", "sbx-"} {
		t.Run(prefix, func(t *testing.T) { checkPodInventory(t, prefix) })
	}
}
func checkPodInventory(t *testing.T, prefix string) {
	token := strings.Repeat("X", 43)
	hash := sha256.Sum256([]byte(token))
	unprivileged := false
	policy, err := NewPolicy(Config{
		Backends: map[string]BackendConfig{"standard": {URL: "https://standard.test"}, "offline": {URL: "https://offline.test"}},
		Pools: map[string]PoolConfig{
			"standard":  {Backend: "standard", Pool: "pod", Privileged: &unprivileged},
			"alternate": {Backend: "offline", Pool: "alt", Privileged: &unprivileged},
			"hidden":    {Backend: "standard", Pool: "hidden", Privileged: &unprivileged},
		},
		Principals: map[string]PrincipalConfig{"daemon": {
			TokenSHA256: hex.EncodeToString(hash[:]), Pools: []string{"standard", "alternate"},
			BackendPrincipals: map[string]string{"standard": "agent", "offline": "unused"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	routeStore := RouteStore{Directory: t.TempDir()}
	principal, ok := policy.Authenticate("Bearer " + token)
	if !ok {
		t.Fatal("missing test principal")
	}
	route, _ := principal.Route("standard")
	key := WorkspaceKey(principal.Name, "mine")
	if err := routeStore.Save(key, route.Record); err != nil {
		t.Fatal(err)
	}
	foreignKey := WorkspaceKey("foreign-daemon", "foreign")
	if err := routeStore.Save(foreignKey, route.Record); err != nil {
		t.Fatal(err)
	}
	slot := func(key string) string {
		return prefix + strings.TrimPrefix(podspec.WorkspaceName(route.Principal, strings.TrimPrefix(WorkspacePath(key, route.Alias), "/v1/sandboxes/"), "instance"), "workspace-")
	}
	upstream := backendFunc(func(_ context.Context, route Route, method, path string, _ io.Reader, _ string) (*http.Response, error) {
		if method != http.MethodGet || path != "/v1/pods" {
			t.Errorf("unexpected upstream call: %s %s", method, path)
		}
		if route.Backend == "offline" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{"error":"Unknown endpoint."}`))}, nil
		}
		if route.Principal != "agent" {
			t.Errorf("unexpected upstream principal: %s", route.Principal)
		}
		data := `{"instance":"instance","pods":[
			{"name":"warm","profile":"pod","privileged":false,"namespace":"sandbox","warmPool":true,"reservationId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","state":"starting","phase":"Pending","createdAt":"2026-12-07T09:59:47Z","private":"hidden"},
			{"name":"claimed","reservationId":"invalid","profile":"pod","privileged":false,"warmPool":false,"workspaceSlot":"` + slot(key) + `"},
			{"name":"other","profile":"pod","privileged":false,"warmPool":false,"workspaceSlot":"` + slot(foreignKey) + `"},
			{"name":"foreign","profile":"hidden","privileged":false,"workspaceSlot":"` + slot(key) + `"},
			{"name":"unexpected-privilege","profile":"pod","privileged":true}
		]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	handler := NewGateway(policy, routeStore, upstream, nil)
	req := httptest.NewRequest(http.MethodGet, "/v1/gateway/pods", nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request got %d", resp.Code)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	var data struct {
		Pods        []map[string]any `json:"pods"`
		Unavailable []string         `json:"unavailable"`
	}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &data) != nil ||
		len(data.Pods) != 3 || data.Pods[0]["name"] != "warm" || data.Pods[0]["profile"] != "standard" ||
		data.Pods[0]["controller"] != "standard" || data.Pods[0]["reservationId"] != strings.Repeat("a", 32) || data.Pods[0]["private"] != nil ||
		data.Pods[0]["createdAt"] != "2026-12-07T09:59:47Z" ||
		len(data.Unavailable) != 1 || data.Unavailable[0] != "offline" {
		t.Fatalf("unexpected pod inventory: %d %s", resp.Code, resp.Body)
	}
	if data.Pods[1]["workspaceId"] != nil || data.Pods[1]["workspaceSlot"] != nil || data.Pods[1]["reservationId"] != nil {
		t.Fatalf("ordinary inventory exposed the correlation: %s", resp.Body)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/gateway/pods", strings.NewReader(`{"workspaceIds":["mine","foreign"]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	data.Pods = nil
	var expected any
	if prefix == "workspace-" {
		expected = "mine"
	}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &data) != nil ||
		len(data.Pods) != 3 || data.Pods[0]["workspaceId"] != nil ||
		data.Pods[1]["workspaceId"] != expected || data.Pods[1]["workspaceSlot"] != nil || data.Pods[2]["workspaceId"] != nil {
		t.Fatalf("unexpected workspace correlation: %d %s", resp.Code, resp.Body)
	}

}
