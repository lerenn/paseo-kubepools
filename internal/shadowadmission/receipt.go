package shadowadmission

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// Target is stable across admission leaders. A parked target includes the
// retained checkpoint and a globally unique cycle, even on a reused route.
type Target struct {
	WorkspaceID     string `json:"workspaceId"`
	CycleID         string `json:"cycleId"`
	OwnerID         string `json:"ownerId"`
	OwnerGeneration int64  `json:"ownerGeneration"`
	RouteID         string `json:"routeId"`
	RouteGeneration int64  `json:"routeGeneration"`
	CheckpointID    string `json:"checkpointId"`
	SessionID       string `json:"sessionId"`
}

// ReturnRequested identifies the single conditional handoff to storage.
// No admission term or writer identity crosses this boundary.
type ReturnRequested struct {
	Target
	ProviderTerm     int64  `json:"providerTerm"`
	BarrierID        string `json:"barrierId"`
	SnapshotRevision int64  `json:"snapshotRevision"`
	RequestID        string `json:"requestId"`
	ReservationID    string `json:"reservationId"`
}

// Receipt is the complete, unchanged sandbox.restore.v1 result. Only the
// restoration authority can supply the receipt and writer identifiers.
type Receipt struct {
	ReturnRequested
	Version   string `json:"version"`
	ReceiptID string `json:"receiptId"`
	WriterID  string `json:"writerId"`
}

func present(ids ...string) bool {
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || !utf8.ValidString(id) {
			return false
		}
	}
	return true
}

func positive(n int64) bool { return n > 0 && n <= 1<<53-1 }

// Decode one object without encoding/json's case folding or last-key-wins
// semantics. Caller checks the exact set of required fields.
func object(data []byte) (map[string]json.RawMessage, bool) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if start, _ := d.Token(); start != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		var value json.RawMessage
		if err != nil || !ok || fields[name] != nil || d.Decode(&value) != nil || string(value) == "null" {
			return nil, false
		}
		fields[name] = value
	}
	return fields, true
}

var errReceipt = errors.New("invalid restoration receipt")

// DecodeReceipt validates the wire format only. It cannot confer a grant.
func DecodeReceipt(data []byte) (Receipt, error) {
	fields, ok := object(data)
	var r Receipt
	if !ok || len(fields) != 16 || json.Unmarshal(data, &r) != nil {
		return Receipt{}, errReceipt
	}
	for _, key := range []string{
		"version", "receiptId", "workspaceId", "cycleId", "ownerId", "ownerGeneration",
		"routeId", "routeGeneration", "providerTerm", "barrierId", "snapshotRevision",
		"checkpointId", "sessionId", "requestId", "reservationId", "writerId",
	} {
		if fields[key] == nil {
			return Receipt{}, errReceipt
		}
	}
	if r.Version != "sandbox.restore.v1" ||
		!positive(r.OwnerGeneration) || !positive(r.RouteGeneration) ||
		!positive(r.ProviderTerm) || !positive(r.SnapshotRevision) ||
		!present(r.ReceiptID, r.WorkspaceID, r.CycleID, r.OwnerID, r.RouteID, r.BarrierID,
			r.CheckpointID, r.SessionID, r.RequestID, r.ReservationID, r.WriterID) {
		return Receipt{}, errReceipt
	}
	return r, nil
}

func lookup(data []byte, expected ReturnRequested) (string, Receipt) {
	fields, ok := object(data)
	var status string
	if ok && json.Unmarshal(fields["status"], &status) == nil {
		if status == "absent" && len(fields) == 1 {
			return status, Receipt{}
		}
		if status == "bound" && len(fields) == 2 {
			r, err := DecodeReceipt(fields["receipt"])
			if err == nil && r.ReturnRequested == expected {
				return status, r
			}
		}
	}
	return "unknown", Receipt{}
}
