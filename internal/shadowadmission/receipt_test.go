package shadowadmission

import (
	"bytes"
	"encoding/json"
	"maps"

	"slices"
	"testing"
)

func sample(t *testing.T) ([]byte, Receipt) {
	t.Helper()
	data := []byte(`{
	"version":"sandbox.restore.v1","receiptId":"ack","workspaceId":"example",
	"cycleId":"park","ownerId":"original","ownerGeneration":2,"routeId":"pool-route",
	"routeGeneration":8,"providerTerm":3,"barrierId":"barrier-1","snapshotRevision":12,
	"checkpointId":"saved","sessionId":"native","requestId":"return-1",
	"reservationId":"reservation-1","writerId":"writer-b"
	}`)
	r, err := DecodeReceipt(data)
	check(t, err)
	return data, r
}

func bound(data []byte) []byte {
	return append(append([]byte(`{"status":"bound","receipt":`), data...), '}')
}

func TestReceiptContract(t *testing.T) {
	raw, want := sample(t)
	otherOrder, err := json.Marshal(want)
	check(t, err)
	for _, data := range [][]byte{raw, otherOrder} {
		status, got := lookup(bound(data), want.ReturnRequested)
		if status != "bound" || got != want {
			t.Fatal("wire mismatch")
		}
	}
	var fields map[string]any
	check(t, json.Unmarshal(raw, &fields))
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		original := fields[key]
		for _, bad := range []any{nil, "", " ", false, 0, 1.5, -1, 9007199254740992} {
			fields[key] = bad
			b, _ := json.Marshal(fields)
			if _, err := DecodeReceipt(b); err == nil {
				t.Fatalf("accepted %s=%v", key, bad)
			}
		}
		delete(fields, key)
		b, _ := json.Marshal(fields)
		if _, err := DecodeReceipt(b); err == nil {
			t.Fatalf("missing %s", key)
		}
		fields[key] = original
	}
	for _, in := range []string{
		`{"future":true,`, `{"writerId":"writer-b",`, `{"writer\u0049d":"writer-b",`,
	} {
		if _, err := DecodeReceipt(bytes.Replace(raw, []byte("{"), []byte(in), 1)); err == nil {
			t.Fatal(in)
		}
	}
	for _, data := range [][]byte{
		bytes.Replace(raw, []byte("writerId"), []byte("WriterId"), 1),
		append(raw, '0'), nil, []byte("[]"), []byte("null"),
	} {
		if _, err := DecodeReceipt(data); err == nil {
			t.Fatal("malformed receipt")
		}
	}
	for _, data := range []string{
		`{"status":"absent","receipt":null}`, `{"status":"absent","status":"absent"}`,
		`{"status":"absent","extra":1}`, `{"status":"bound"}`, `{"status":"unknown"}`,
		`{"status":"absent","receipt":` + string(raw) + "}", `{"status":"unknown","receipt":` + string(raw) + "}",
	} {
		if status, _ := lookup([]byte(data), want.ReturnRequested); status != "unknown" {
			t.Fatal(data)
		}
	}
}

// A different value in any part of the issued operation invalidates proof.
func TestReceiptScope(t *testing.T) {
	raw, r := sample(t)
	for _, change := range []func(*ReturnRequested){
		func(x *ReturnRequested) { x.WorkspaceID += "x" }, func(x *ReturnRequested) { x.CycleID += "x" },
		func(x *ReturnRequested) { x.OwnerID += "x" }, func(x *ReturnRequested) { x.OwnerGeneration++ },
		func(x *ReturnRequested) { x.RouteID += "x" }, func(x *ReturnRequested) { x.RouteGeneration++ },
		func(x *ReturnRequested) { x.ProviderTerm++ }, func(x *ReturnRequested) { x.SnapshotRevision++ },
		func(x *ReturnRequested) { x.BarrierID += "x" }, func(x *ReturnRequested) { x.CheckpointID += "x" },
		func(x *ReturnRequested) { x.SessionID += "x" }, func(x *ReturnRequested) { x.RequestID += "x" },
		func(x *ReturnRequested) { x.ReservationID += "x" },
	} {
		op := r.ReturnRequested
		change(&op)
		if status, _ := lookup(bound(raw), op); status != "unknown" {
			t.Fatalf("accepted %+v", op)
		}
	}
}
