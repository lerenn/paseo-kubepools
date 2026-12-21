// Package lifecycle writes bounded workspace incident records to the component's
// existing log stream. Callers must never pass diagnostic messages as fields.
package lifecycle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

const (
	WorkspaceHeader   = "X-Paseo-Lifecycle-Workspace"
	LaunchHeader      = "X-Paseo-Lifecycle-Launch"
	ExecHeader        = "X-Paseo-Lifecycle-Exec"
	PodHeader         = "X-Paseo-Lifecycle-Pod"
	ReservationHeader = "X-Paseo-Lifecycle-Reservation"
)

var (
	digest       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reservation  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	uuid         = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	instanceName = regexp.MustCompile(`^(sbx|workspace)-[0-9a-f]{32}$`)
)

type Identity struct {
	WorkspaceKey  string `json:"workspaceKey,omitempty"`
	LaunchID      string `json:"launchId,omitempty"`
	ReservationID string `json:"reservationId,omitempty"`
	PodUID        string `json:"podUid,omitempty"`
	ExecID        string `json:"execId,omitempty"`
	Sandbox       string `json:"sandbox,omitempty"`
}

func WorkspaceKey(workspace string) string {
	sum := sha256.Sum256([]byte(workspace))
	return hex.EncodeToString(sum[:])
}

func NewExecID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func valid(re *regexp.Regexp, value string) string {
	if re.MatchString(value) {
		return value
	}
	return ""
}

func (id Identity) Sanitized() Identity {
	return Identity{
		WorkspaceKey: valid(digest, id.WorkspaceKey), LaunchID: valid(uuid, id.LaunchID),
		ReservationID: valid(reservation, id.ReservationID), PodUID: valid(uuid, id.PodUID),
		ExecID: valid(reservation, id.ExecID), Sandbox: valid(instanceName, id.Sandbox),
	}
}

func header(h http.Header, name string) string {
	values := h.Values(name)
	if len(values) == 1 {
		return values[0]
	}
	return ""
}

// Incoming reads Gateway metadata after the controller authenticates the peer.
func Incoming(h http.Header) Identity {
	return (Identity{
		WorkspaceKey: header(h, WorkspaceHeader), LaunchID: header(h, LaunchHeader),
		ExecID: header(h, ExecHeader),
	}).Sanitized()
}

func ExecResponse(h http.Header, id Identity) Identity {
	id.PodUID = header(h, PodHeader)
	id.ReservationID = header(h, ReservationHeader)
	id.LaunchID = header(h, LaunchHeader)
	return id.Sanitized()
}

type contextKey struct{}

func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, contextKey{}, id.Sanitized())
}

func Forward(ctx context.Context, h http.Header) {
	id, ok := ctx.Value(contextKey{}).(Identity)
	if !ok {
		return
	}
	for name, value := range map[string]string{
		WorkspaceHeader: id.WorkspaceKey, LaunchHeader: id.LaunchID, ExecHeader: id.ExecID,
	} {
		if value != "" {
			h.Set(name, value)
		}
	}
}

type Record struct {
	Identity
	Component string `json:"component"`
	Phase     string `json:"phase"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason,omitempty"`
	ElapsedMS *int64 `json:"elapsedMs,omitempty"`
}

func (r Record) JSON(now time.Time) []byte {
	if (r.Component != "controller" && r.Component != "gateway") || !allowedTransition(r.Phase, r.Outcome) {
		return nil
	}
	r.Identity = r.Identity.Sanitized()
	if !allowedReason(r.Reason) {
		r.Reason = ""
	}
	line, _ := json.Marshal(struct {
		Event   string    `json:"event"`
		Version int       `json:"version"`
		Time    time.Time `json:"time"`
		Record
	}{"sandbox.lifecycle", 1, now.UTC(), r})
	return line
}

func allowedTransition(phase, outcome string) bool {
	switch phase {
	case "route":
		return outcome == "assigned"
	case "exec", "port-forward":
		return outcome == "start" || outcome == "end" || outcome == "failed"
	case "pool":
		return outcome == "eligible" || outcome == "ineligible" || outcome == "enqueued" ||
			outcome == "replenished" || outcome == "discarded" || outcome == "failed"
	case "warm-claim":
		return outcome == "hit" || outcome == "miss"
	case "provision":
		return outcome == "cold-created" || outcome == "failed"
	case "readiness":
		return outcome == "ready" || outcome == "not-ready"
	case "pod":
		return outcome == "failed"
	case "deletion":
		return outcome == "requested" || outcome == "failed"
	case "termination":
		return outcome == "started" || outcome == "stuck"
	case "cleanup":
		return outcome == "completed" || outcome == "failed"
	case "replacement":
		return outcome == "started" || outcome == "retired"
	default:
		return false
	}
}

func allowedReason(reason string) bool {
	switch reason {
	case "empty", "incompatible", "unavailable", "disabled", "pod-starting", "assigned",
		"reservation-gone", "inventory-expired", "inventory-invalid",
		"no-inventory-after-restart", "pod-not-live", "checkout-mismatch", "revision-mismatch",
		"base-changed", "readiness-timeout", "pod-create-failed", "reservation-assigned",
		"checkout-replaced", "revision-replaced", "duplicate-standby",
		"idle-timeout", "stranded-claim", "deleted-by-request", "pod-failed",
		"profile-changed", "controller-updated", "disconnected", "rejected",
		"transport", "nonzero", "protocol", "complete", "writer-unconfirmed":
		return true
	default:
		return false
	}
}

func Write(record Record) {
	if line := record.JSON(time.Now()); line != nil {
		fmt.Println(string(line))
	}
}
