package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

func (g *Gateway) serveParking(w http.ResponseWriter, r *http.Request, p Principal, path string) {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.RequestURI(), "/v1/gateway/parking/") {
		sendError(w, http.StatusNotFound, "Unknown endpoint.")
		return
	}
	action := strings.TrimPrefix(path, "/v1/parking/")
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(4 * time.Second))
	q, ok := parking.ParseGatewayRequest(r.Body, action)
	_ = rc.SetReadDeadline(time.Time{})
	if !ok || (q.ExpectedProfile != "" && !identifier.MatchString(q.ExpectedProfile)) || len(r.Header.Values("Authorization")) != 1 || r.Header.Get(sandboxAPIHeader) != initialSandboxAPI ||
		!parkingHeader(r.Header, "Content-Type", "application/json") || len(r.Header.Values("Content-Encoding")) != 0 {
		sendError(w, http.StatusBadRequest, "Invalid parking request.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	sendJSON(w, http.StatusOK, g.forwardParking(ctx, p, action, q))
}

// Use only the principal's preconfigured enrollment and its existing route.
// Never create a route or start a sandbox in response to a parking request.
func (g *Gateway) forwardParking(ctx context.Context, p Principal, action string, q parking.GatewayRequest) parking.Result {
	unavailable := q.Held("gateway_unavailable")
	if q.OperationID != "" && action == "status" {
		unavailable = q.Unknown()
	}
	route, ok := p.parking[q.WorkspaceID]
	if !ok || g.leader == nil || !g.ready() ||
		(q.ExpectedPrivileged != nil && (q.ExpectedProfile != route.Alias || *q.ExpectedPrivileged != route.Privileged)) {
		return unavailable
	}
	if action != "status" {
		release, entered := g.leader.EnterMutation(ctx)
		if !entered {
			return unavailable
		}
		defer release()
	}
	key := WorkspaceKey(p.Name, q.WorkspaceID)
	unlock, err := g.lockWorkspace(ctx, key)
	if err != nil {
		return unavailable
	}
	defer unlock()
	record, err := g.store.Load(key)
	if err != nil || record != route.Record {
		return unavailable
	}
	profiles, err := g.authorizedProfiles(ctx, route)
	if err != nil || listed(profiles, route) == nil || !g.ready() {
		return unavailable
	}
	mapped := q.Request
	mapped.WorkspaceID = strings.TrimPrefix(SandboxPath(key, route.Alias), "/v1/sandboxes/")
	payload, err := json.Marshal(mapped)
	if err != nil {
		return unavailable
	}
	// Once submitted, a transport error can hide a committed operation.
	if q.OperationID != "" {
		unavailable = q.Unknown()
	}
	resp, err := g.upstream.RoundTrip(ctx, route, http.MethodPost, "/v1/parking/"+action, bytes.NewReader(payload), "application/json")
	if err != nil {
		return unavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !parkingHeader(resp.Header, sandboxAPIHeader, initialSandboxAPI) ||
		!parkingHeader(resp.Header, "Content-Type", "application/json") || len(resp.Header.Values(rolloutRetryHeader)) != 0 ||
		len(resp.Header.Values("Content-Encoding")) != 0 {
		return unavailable
	}
	result, valid := parking.ParseResult(resp.Body, action, mapped)
	if !valid || ctx.Err() != nil || !g.ready() {
		return unavailable
	}
	result.WorkspaceID = q.WorkspaceID
	return result
}

func parkingHeader(header http.Header, name, value string) bool {
	return len(header.Values(name)) == 1 && header.Get(name) == value
}
