package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/parking"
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
	if !ok || (q.ExpectedProfile != "" && !identifier.MatchString(q.ExpectedProfile)) || len(r.Header.Values("Authorization")) != 1 || r.Header.Get(workspaceAPIHeader) != initialWorkspaceAPI ||
		!parkingHeader(r.Header, "Content-Type", "application/json") || len(r.Header.Values("Content-Encoding")) != 0 {
		sendError(w, http.StatusBadRequest, "Invalid parking request.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	details := q.ExpectedPrivileged != nil && q.Availability(action, r.Header.Values(parking.AvailabilityHeader))
	if p.parking == nil && !details {
		sendError(w, http.StatusNotFound, "Unknown endpoint.")
		return
	}
	sendJSON(w, http.StatusOK, g.forwardParking(ctx, p, action, q, details))
}

// Use only the principal's preconfigured enrollment and its existing route.
// Never create a route or start a workspace in response to a parking request.
func (g *Gateway) forwardParking(ctx context.Context, p Principal, action string, q parking.GatewayRequest, details bool) parking.Result {
	unavailable := q.Held("gateway_unavailable")
	if q.OperationID != "" && action == "status" {
		unavailable = q.Unknown()
	}
	route, enrolled := p.parking[q.WorkspaceID]
	if g.leader == nil || !g.ready() {
		return unavailable
	}
	// Answer solely from this principal's enrollment and the requested
	// grant. Never look up or reveal an unenrolled ID's saved route.
	if !enrolled {
		requested, ok := p.Route(q.ExpectedProfile)
		if !details || !ok || q.ExpectedPrivileged == nil || *q.ExpectedPrivileged != requested.Privileged {
			return unavailable
		}
		pools, err := g.authorizedPools(ctx, requested)
		if err != nil || listed(pools, requested) == nil || ctx.Err() != nil || !g.ready() {
			return unavailable
		}
		return q.Held("not_enrolled")
	}
	if q.ExpectedPrivileged != nil && (q.ExpectedProfile != route.Alias || *q.ExpectedPrivileged != route.Privileged) {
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
	missing := details && errors.Is(err, os.ErrNotExist)
	if !missing && (err != nil || record != route.Record) {
		return unavailable
	}
	pools, err := g.authorizedPools(ctx, route)
	if err != nil || listed(pools, route) == nil || !g.ready() || ctx.Err() != nil {
		return unavailable
	}
	if missing {
		if g.store.confirmedAbsent(key, g.storeDir) && g.ready() && ctx.Err() == nil {
			return q.Held("no_route")
		}
		return unavailable
	}
	mapped := q.Request
	mapped.WorkspaceID = strings.TrimPrefix(WorkspacePath(key, route.Alias), "/v1/sandboxes/")
	payload, err := json.Marshal(mapped)
	if err != nil {
		return unavailable
	}
	// Once submitted, a transport error can hide a committed operation.
	if q.OperationID != "" {
		unavailable = q.Unknown()
	}
	route.parkingAvailability = details
	resp, err := g.upstream.RoundTrip(ctx, route, http.MethodPost, "/v1/parking/"+action, bytes.NewReader(payload), "application/json")
	if err != nil {
		return unavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !parkingHeader(resp.Header, workspaceAPIHeader, initialWorkspaceAPI) ||
		!parkingHeader(resp.Header, "Content-Type", "application/json") || len(resp.Header.Values(rolloutRetryHeader)) != 0 ||
		len(resp.Header.Values("Content-Encoding")) != 0 {
		return unavailable
	}
	result, valid := parking.ParseControllerResult(resp.Body, action, mapped, details)
	if !valid || ctx.Err() != nil || !g.ready() {
		return unavailable
	}
	result.WorkspaceID = q.WorkspaceID
	return result
}

func parkingHeader(header http.Header, name, value string) bool {
	return len(header.Values(name)) == 1 && header.Get(name) == value
}
