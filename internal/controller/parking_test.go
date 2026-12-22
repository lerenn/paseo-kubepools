package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/parking"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

type parkingFixture struct {
	current, exact parking.Snapshot
	lost           bool
	writes, reads  int
}

func (f *parkingFixture) Lookup(_ context.Context, p, s, id string) (parking.Snapshot, error) {
	f.reads++
	if id != "" {
		return f.exact, nil
	}
	return f.current, nil
}
func (f *parkingFixture) Apply(_ context.Context, p, s string, o parking.Operation) error {
	f.writes++
	if f.lost {
		return errors.New("no receipt")
	}
	return nil
}

func parkingHandler(t *testing.T) (*Handler, *parkingFixture, parking.Request) {
	t.Helper()
	c := &Controller{pools: map[string]controllerPool{"small": {}, "large": {}}}
	c.writers.serviceName = "controller"
	h, err := New(map[string]Principal{"worker": {GatewayIdentity: "gateway.example.test", Pools: []string{"small", "large"}}}, false, &stubLeader{accept: true}, c)
	if err != nil {
		t.Fatal(err)
	}
	q := parking.Request{WorkspaceID: "gw-" + strings.Repeat("c", 64), OperationID: "first", ExpectedRevision: strings.Repeat("a", 64)}
	f := &parkingFixture{}
	f.current = parking.Snapshot{Principal: "worker", Sandbox: podspec.EnrollmentKey("worker", q.WorkspaceID, c.writers.serviceName), Pool: "small", Revision: q.ExpectedRevision, State: "running", CanPark: true}
	f.exact = f.current
	f.exact.State = "parked"
	f.exact.CanPark = false
	f.exact.Operation = &parking.Operation{Action: "park", ID: q.OperationID, ExpectedRevision: q.ExpectedRevision}
	f.exact.Revision = strings.Repeat("b", 64)
	return h, f, q
}

func TestParkingRequiresOptInAndVerifiedGateway(t *testing.T) {
	base, f, q := parkingHandler(t)
	enabled := base.WithParkingBackend(f)
	expectedPool := "small"
	expectedPrivilege := "false"
	call := func(h *Handler, body, dns string) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/parking/park", strings.NewReader(body))
		r.Header.Set(apiHeader, "2")
		r.Header.Set("X-Paseo-Sandbox-Profile", expectedPool)
		r.Header.Set("X-Paseo-Sandbox-Privileged", expectedPrivilege)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Paseo-Backend-Principal", "worker")
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{dns}}}}}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Header().Get(retryHeader) != "" {
			t.Fatal("unexpected retry")
		}
		return w.Code
	}
	b, _ := json.Marshal(q)
	if call(base, string(b), "gateway.example.test") != 404 || call(enabled, string(b), "other.example.test") != 401 {
		t.Fatal("unexpected access")
	}
	for _, extra := range []string{`"actor":"other"`, `"expected\u0052evision":"extra"`, `"principal":"worker"`, `"action":"park"`, `"operationId":null`} {
		if call(enabled, "{"+extra+","+string(b[1:]), "gateway.example.test") != 400 {
			t.Fatal("invalid field accepted")
		}
	}
	if f.reads != 0 || f.writes != 0 {
		t.Fatal("backend contacted")
	}
	expectedPrivilege = "true"
	if call(enabled, string(b), "gateway.example.test") != 403 {
		t.Fatal("privilege drift")
	}
	expectedPrivilege = "false"
	expectedPool = "large"
	if call(enabled, string(b), "gateway.example.test") != 200 || f.writes != 0 {
		t.Fatal("assignment drift")
	}
	expectedPool = "small"
	f.reads = 0
	if call(enabled, string(b), "gateway.example.test") != 200 || f.writes != 1 || f.reads != 2 {
		t.Fatal("operation missing")
	}
}

func TestParkingOnlyReportsExactReceipt(t *testing.T) {
	base, f, q := parkingHandler(t)
	h := base.WithParkingBackend(f)
	do := func(action string, query parking.Request) parking.Result {
		return h.parkingResult(t.Context(), "worker", "small", action, query, false)
	}
	status := parking.Request{WorkspaceID: q.WorkspaceID, OperationID: q.OperationID}
	f.lost = true
	if got := do("park", q); got != q.Unknown() || f.writes != 1 || f.reads != 1 {
		t.Fatal(got)
	}
	if got := do("status", status); got.State != "parked" || got.CanRequeue || f.writes != 1 {
		t.Fatal(got)
	}
	f.current = f.exact
	f.current.CanRequeue = true
	if got := do("park", q); got.HoldReason != "revision_changed" || f.writes != 1 {
		t.Fatal(got)
	}
	f.lost = false
	q.OperationID = "second"
	q.ExpectedRevision = f.current.Revision
	f.exact.Operation = &parking.Operation{Action: "requeue", ID: q.OperationID, ExpectedRevision: q.ExpectedRevision}
	f.exact.Revision = strings.Repeat("d", 64)
	f.exact.State = "queued"
	if got := do("requeue", q); got.State != "queued" || got.CanPark || f.writes != 2 {
		t.Fatal(got)
	}
	f.exact.State = "running"
	if got := do("status", status); got != status.Unknown() {
		t.Fatal(got)
	}
	status.OperationID = q.OperationID
	if got := do("status", status); got.State != "running" || got.CanPark || f.writes != 2 {
		t.Fatal(got)
	}
}

func TestParkingFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name       string
		change     func(*parkingFixture)
		wantWrites int
	}{
		{"stale", func(f *parkingFixture) { f.current.Revision = strings.Repeat("d", 64) }, 0},
		{"busy", func(f *parkingFixture) { f.current.CanPark = false }, 0},
		{"principal", func(f *parkingFixture) { f.current.Principal = "other" }, 0},
		{"assignment", func(f *parkingFixture) { f.current.Sandbox = "other" }, 0},
		{"profile", func(f *parkingFixture) { f.current.Pool = "other" }, 0},
		{"receipt", func(f *parkingFixture) { f.exact.Operation.ID = "another" }, 1},
		{"reused revision", func(f *parkingFixture) { f.exact.Revision = f.current.Revision }, 1},
		{"previous revision", func(f *parkingFixture) { f.exact.Operation.ExpectedRevision = strings.Repeat("d", 64) }, 1},
		{"phase", func(f *parkingFixture) { f.exact.State = "queued" }, 1},
		{"history grants", func(f *parkingFixture) { f.exact.CanRequeue = true }, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, f, q := parkingHandler(t)
			test.change(f)
			got := h.WithParkingBackend(f).parkingResult(t.Context(), "worker", "small", "park", q, false)
			if got.CanPark || got.CanRequeue || f.writes != test.wantWrites || test.wantWrites == 0 && got.State != "held" || test.wantWrites == 1 && got != q.Unknown() {
				t.Fatal(got)
			}
		})
	}
}
