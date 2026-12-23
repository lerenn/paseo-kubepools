// Package parking defines the manual parking protocol. It has no scheduler
// and owns no worker state.
package parking

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const MaxBody = 4096

type Operation struct {
	Action           string `json:"action"`
	ID               string `json:"id"`
	ExpectedRevision string `json:"expectedRevision"`
}

// CompletedCycles accepts the alternating, append-only operations stored by
// the local controller. Job receipts can precede the first Park.
func CompletedCycles(history []Operation) bool {
	return ValidHistory(history, false)
}

// ValidHistory also checks an accepted Park that has not been resumed.
func ValidHistory(history []Operation, parked bool) bool {
	if (len(history)%2 == 1) != parked {
		return false
	}
	seen := make(map[string]bool)
	for i, op := range history {
		if op.Action != [2]string{"park", "requeue"}[i%2] || seen[op.ID] ||
			!identifier.MatchString(op.ID) || !revision.MatchString(op.ExpectedRevision) {
			return false
		}
		seen[op.ID] = true
	}
	return true
}

// Snapshot is a verified observation from the service that owns the durable
// operation. A historical observation can never enable another action.
type Snapshot struct {
	Principal  string     `json:"principal"`
	Sandbox    string     `json:"sandbox"`
	Pool       string     `json:"profile"`
	Revision   string     `json:"revision"`
	State      string     `json:"state"`
	Operation  *Operation `json:"operation,omitempty"`
	CanPark    bool       `json:"canPark"`
	CanRequeue bool       `json:"canRequeue"`
	HoldReason string     `json:"holdReason,omitempty"`
}

// Request carries no identity assertions. The route determines the action.
type Request struct {
	WorkspaceID      string `json:"workspaceId"`
	OperationID      string `json:"operationId,omitempty"`
	ExpectedRevision string `json:"expectedRevision,omitempty"`
}

type Result struct {
	WorkspaceID string `json:"workspaceId"`
	OperationID string `json:"operationId,omitempty"`
	State       string `json:"state"`
	Revision    string `json:"revision"`
	CanPark     bool   `json:"canPark"`
	CanRequeue  bool   `json:"canRequeue"`
	HoldReason  string `json:"holdReason,omitempty"`
}

var (
	identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$`)
	revision   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Require the exact field names and types. Comparing with the encoding of
// the typed value rejects null, aliases, missing fields and empty optionals.
// Token inspection also rejects duplicate names, including escaped aliases.
func decode(r io.Reader, dst any) bool {
	b, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil || len(b) > MaxBody || !utf8.Valid(b) || json.Unmarshal(b, dst) != nil {
		return false
	}
	encoded, err := json.Marshal(dst)
	if err != nil {
		return false
	}
	return sameObject(b, encoded)
}

func sameObject(input, expected []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(expected, &fields) != nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(input))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return false
	}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if !ok || err != nil {
			return false
		}
		want, ok := fields[name]
		if !ok {
			return false
		}
		delete(fields, name)
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return false
		}
		if want[0] == '{' {
			if !sameObject(raw, want) {
				return false
			}
		} else if want[0] == '"' {
			var s string
			if raw[0] != '"' || !pairedSurrogates(raw) || json.Unmarshal(raw, &s) != nil {
				return false
			}
			value, _ := json.Marshal(s)
			if !bytes.Equal(value, want) {
				return false
			}
		} else if !bytes.Equal(raw, want) {
			return false
		}
	}
	end, err := d.Token()
	return err == nil && end == json.Delim('}') && len(fields) == 0
}

// encoding/json substitutes U+FFFD for lone surrogate escapes. Reject
// those spellings instead of routing them to an unrelated valid ID. The
// decoder has already checked JSON syntax, including all escape lengths.
func pairedSurrogates(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		if !utf16.IsSurrogate(rune(unit)) {
			continue
		}
		if unit >= 0xdc00 || i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

// Logical IDs have the same limits as Gateway launch. They are opaque
// inputs to the existing principal mapping, never backend names or paths.
func logicalWorkspace(id string) bool {
	return id != "" && utf8.ValidString(id) && !strings.ContainsRune(id, 0) && len(utf16.Encode([]rune(id))) <= 200
}

// GatewayRequest carries optional preconditions derived from the assigned
// workspace. They can only narrow an existing enrollment. The controller and
// older Gateways continue to reject both fields on their strict Request wire.
type GatewayRequest struct {
	Request
	ExpectedProfile    string `json:"expectedProfile,omitempty"`
	ExpectedPrivileged *bool  `json:"expectedPrivileged,omitempty"`
}

func ParseGatewayRequest(r io.Reader, action string) (GatewayRequest, bool) {
	var q GatewayRequest
	if !decode(r, &q) || !logicalWorkspace(q.WorkspaceID) || !q.valid(action) || (q.ExpectedProfile == "") != (q.ExpectedPrivileged == nil) {
		return GatewayRequest{}, false
	}
	return q, true
}

func ParseRequest(r io.Reader, action string) (Request, bool) {
	var q Request
	if !decode(r, &q) || !identifier.MatchString(q.WorkspaceID) || !q.valid(action) {
		return Request{}, false
	}
	return q, true
}

func (q Request) valid(action string) bool {
	switch action {
	case "status":
		return q.ExpectedRevision == "" && (q.OperationID == "" || identifier.MatchString(q.OperationID))
	case "park", "requeue":
		return identifier.MatchString(q.OperationID) && revision.MatchString(q.ExpectedRevision)
	default:
		return false
	}
}

func ParseSnapshot(r io.Reader) (Snapshot, bool) {
	var s Snapshot
	ok := decode(r, &s)
	return s, ok
}

func (s Snapshot) Matches(principal, instance, id string) bool {
	if s.Principal != principal || s.Sandbox != instance || s.Pool == "" || !revision.MatchString(s.Revision) {
		return false
	}
	if id != "" && (s.Operation == nil || s.Operation.ID != id || s.CanPark || s.CanRequeue) {
		return false
	}
	if op := s.Operation; op != nil {
		if !identifier.MatchString(op.ID) || !revision.MatchString(op.ExpectedRevision) || op.ExpectedRevision == s.Revision {
			return false
		}
	}
	if (s.CanPark || s.CanRequeue) && s.HoldReason != "" {
		return false
	}
	switch s.State {
	case "running":
		if id != "" {
			return s.Operation.Action == "requeue" && s.HoldReason == ""
		}
		return s.Operation == nil && !s.CanRequeue && (s.HoldReason == "" || s.HoldReason == "activity_unverified")
	case "parking":
		return s.Operation != nil && s.Operation.Action == "park" && !s.CanPark && !s.CanRequeue && (s.HoldReason == "" || s.HoldReason == "retirement_unconfirmed")
	case "parked":
		return s.Operation != nil && s.Operation.Action == "park" && !s.CanPark && (s.HoldReason == "" || s.HoldReason == "queue_unavailable")
	case "queued", "restoring":
		return s.Operation != nil && s.Operation.Action == "requeue" && !s.CanPark && !s.CanRequeue && s.HoldReason == ""
	}
	return false
}

func (s Snapshot) Result(workspace string) Result {
	out := Result{WorkspaceID: workspace, State: s.State, Revision: s.Revision, CanPark: s.CanPark, CanRequeue: s.CanRequeue, HoldReason: s.HoldReason}
	if s.Operation != nil {
		out.OperationID = s.Operation.ID
	}
	return out
}

func (q Request) Held(reason string) Result {
	return Result{WorkspaceID: q.WorkspaceID, OperationID: q.OperationID, State: "held", Revision: "unavailable", HoldReason: reason}
}

func (q Request) Unknown() Result {
	out := q.Held("operation_unknown")
	out.State = "unknown"
	return out
}
