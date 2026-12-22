package controller

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/parking"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

// ParkingBackend owns enrollment, authorization and durable writer exclusion.
// Lookup is passive. Apply must atomically recheck the revision and the single-use
// grant for this exact target and operation, reject reuse across restarts, and
// return nil only after durable acceptance. Requeue never resumes execution.
type ParkingBackend interface {
	Lookup(ctx context.Context, principal, key, operationID string) (parking.Snapshot, error)
	Apply(ctx context.Context, principal, key string, op parking.Operation) error
}

// WithParkingBackend opts a separate handler into manual parking.
func (h *Handler) WithParkingBackend(b ParkingBackend) *Handler {
	clone := *h
	clone.parking = b
	return &clone
}

var mappedWorkspace = regexp.MustCompile(`^gw-[0-9a-f]{64}$`)

func (h *Handler) serveParking(w http.ResponseWriter, r *http.Request, principal, path string) {
	if r.Method != http.MethodPost {
		reject(w, http.StatusNotFound, "Unknown endpoint.")
		return
	}
	if len(r.Header.Values("X-Paseo-Backend-Principal")) != 1 || len(r.Header.Values("Authorization")) != 0 ||
		!verifiedGateway(r.TLS, h.principals[principal].GatewayIdentity) {
		reject(w, http.StatusForbidden, "Verified gateway required.")
		return
	}
	action := strings.TrimPrefix(path, "/v1/parking/")
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(4 * time.Second))
	q, ok := parking.ParseRequest(r.Body, action)
	_ = rc.SetReadDeadline(time.Time{})
	if !ok || !mappedWorkspace.MatchString(q.WorkspaceID) || r.Header.Get(apiHeader) != "2" ||
		len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Content-Encoding")) != 0 {
		reject(w, http.StatusBadRequest, "Invalid parking request.")
		return
	}
	// These headers are reconstructed from the enrolled Gateway route.
	pool := r.Header.Get("X-Paseo-Sandbox-Profile")
	c, valid := h.operations.(*Controller)
	if !valid || c == nil || len(r.Header.Values("X-Paseo-Sandbox-Profile")) != 1 || len(r.Header.Values("X-Paseo-Sandbox-Privileged")) != 1 {
		reject(w, http.StatusForbidden, "Verified pool required.")
		return
	}
	configured, exists := c.pools[pool]
	if !exists || r.Header.Get("X-Paseo-Sandbox-Privileged") != strconv.FormatBool(configured.docker) || !slices.Contains(h.principals[principal].Pools, pool) {
		reject(w, http.StatusForbidden, "Unavailable parking pool.")
		return
	}
	details := q.Availability(action, r.Header.Values(parking.AvailabilityHeader))
	sendJSON(w, http.StatusOK, h.parkingResult(r.Context(), principal, pool, action, q, details))
}

func (h *Handler) parkingResult(ctx context.Context, principal, pool, action string, q parking.Request, details bool) parking.Result {
	unavailable := q.Held("authority_unavailable")
	if action == "status" && q.OperationID != "" {
		unavailable = q.Unknown()
	}
	c, ok := h.operations.(*Controller)
	if !ok || c == nil || c.writers.serviceName == "" || h.leader == nil || !h.ready() || ctx.Err() != nil {
		return unavailable
	}
	key := podspec.EnrollmentKey(principal, q.WorkspaceID, c.writers.serviceName)
	if c.manual {
		key = c.workspaceName(Request{Principal: principal, Workspace: q.WorkspaceID})
		unlock, err := c.lockWorkspace(ctx, key)
		if err != nil {
			return unavailable
		}
		resolved, pod, err := c.resolveInstance(ctx, principal, key)
		if err == nil && pod == nil && details && action == "status" && q.OperationID == "" &&
			c.retiredSession(ctx, principal, pool, resolved) && h.ready() {
			unlock()
			return q.Held("no_active_instance")
		}
		unlock()
		if err != nil {
			return unavailable
		}
		key = resolved
	}
	read := func(id string) (parking.Snapshot, bool) {
		s, err := h.parking.Lookup(ctx, principal, key, id)
		return s, err == nil && ctx.Err() == nil && h.ready() && s.Matches(principal, key, id) && s.Pool == pool
	}
	// Ordinary Status can retire a pod. Never use it to reconcile a receipt.
	if action == "status" {
		s, valid := read(q.OperationID)
		if !valid {
			return unavailable
		}
		return s.Result(q.WorkspaceID)
	}
	release, ok := h.leader.EnterMutation(ctx)
	if !ok {
		return unavailable
	}
	defer release()
	before, valid := read("")
	if !valid {
		return unavailable
	}
	if before.Revision != q.ExpectedRevision {
		return q.Held("revision_changed")
	}
	if before.Operation != nil && before.Operation.ID == q.OperationID {
		return q.Held("operation_conflict")
	}
	if !(action == "park" && before.CanPark || action == "requeue" && before.CanRequeue) {
		return q.Held("not_eligible")
	}
	op := parking.Operation{Action: action, ID: q.OperationID, ExpectedRevision: q.ExpectedRevision}
	// An error may follow a committed write. Only a separate, exact read can
	// settle that outcome. Never retry or infer acceptance from current state.
	if err := h.parking.Apply(ctx, principal, key, op); err != nil || ctx.Err() != nil || !h.ready() {
		return q.Unknown()
	}
	after, valid := read(op.ID)
	if !valid || after.Pool != before.Pool || *after.Operation != op || (after.State == "running" && (!c.manual || action != "requeue")) {
		return q.Unknown()
	}
	// API 2 acknowledges restoration separately from the readiness observation.
	if after.State == "running" {
		after.State = "restoring"
	}
	return after.Result(q.WorkspaceID)
}
