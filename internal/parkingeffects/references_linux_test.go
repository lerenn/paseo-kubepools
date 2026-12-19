//go:build linux

package parkingeffects

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/gateway"
	pa "github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

type pinnedSource struct {
	pin         Pin
	live, spent bool
	count       int
	fault       string
	saved       func() bool
}

func (s *pinnedSource) Ready(ctx context.Context, p Pin) error {
	if !s.Live(p) {
		return errHeld
	}
	return ctx.Err()
}
func (s *pinnedSource) Live(p Pin) bool { return s.live && p == s.pin }
func (s *pinnedSource) Frontier(ctx context.Context, i Intent, w pa.Witness, q string) (Frontier, error) {
	f := Frontier{i, q, w.Control.Request.Nonce, i.Grant, true, true, true, s.spent, s.pin.ExpiresUnixMS}
	switch s.fault {
	case "old":
		f.Challenge = sum("wrong")
	case "changed":
		f.Grant.Original.ExpiresUnixMS++
	case "interrupted":
		f.Continuous = false
	case "owner":
		f.Grant.Holder = "foreign"
	case "stale":
		f.UntilUnixMS = 1
	}
	return f, nil
}
func (s *pinnedSource) Spend(ctx context.Context, i Intent, f Frontier, veto func() bool) error {
	s.saved = veto
	if s.fault == "revoke" {
		s.live = false
	}
	if s.spent || !veto() {
		return errHeld
	}
	s.spent = true
	s.count++
	if s.fault == "lost" {
		return errHeld
	}
	return nil
}
func (s *pinnedSource) Readback(ctx context.Context, i Intent, w pa.Witness, q string) (Observation, error) {
	state := State{Session: sum("one"), Retirement: sum("retired"), Writer: sum("new"), Return: sum("request"), Restore: i.PreviousReceipt, Quarantined: true}
	return Observation{i, q, w.Control.Request.Nonce, state, s.pin.ExpiresUnixMS}, nil
}
func (s *pinnedSource) Bind(ctx context.Context, i Intent, o Observation, veto func() bool) error {
	s.saved = veto
	if s.fault == "revoke" {
		s.live = false
	}
	if !veto() {
		return errHeld
	}
	s.count++
	return nil
}
func pinFixture() (*pinnedSource, Snapshot, Intent, pa.Permit) {
	a := pa.Assignment{FrontPrincipal: "original", Workspace: "target", Alias: "compute", Principal: "service", Generation: "9007199254740993", Binding: sum("bytes"), LedgerID: "ledger", Device: "1", Inode: "2"}
	component := strings.TrimPrefix(gateway.SandboxPath(gateway.WorkspaceKey(a.FrontPrincipal, a.Workspace), a.Alias), "/v1/sandboxes/")
	o := Original{a, "cluster", podspec.SandboxName(a.Principal, component, "cluster"), sum("leaf"), "", []byte("bytes")}
	data, _ := json.Marshal([]any{"parking.enrollment.v1", o.Service, o.Sandbox, o.Assignment})
	o.Enrollment = hashBytes(data)
	q := Selectors{o.Enrollment, sum("intake"), sum("session")}
	until := time.Now().Add(time.Hour).UnixMilli()
	s := Snapshot{"9", "", until, []Original{o}, []Selectors{q}}
	raw, _ := json.Marshal(struct {
		ExpiresUnixMS int64
		Originals     []Original
	}{until, s.Originals})
	s.HostID = hashBytes(append([]byte("parking.host.references.v1\x00"), raw...))
	x := &pinnedSource{pin: Pin{a, o.Service, o.Sandbox, o.ControllerLeaf, o.Enrollment, s.Generation, s.HostID, until, q}, live: true}
	g := pa.Grant{Original: pa.Projection{Action: "park", AssignmentGeneration: a.Generation, BindingSHA256: a.Binding, ExpiresUnixMS: until}}
	i := Intent{a, a.Principal, o.Sandbox, o.Enrollment, sum("accept"), sum("intent"), g, "checkpoint", sum("inventory"), sum("capacity"), sum("previous")}
	v := pa.Permit{Head: i.Head, Stage: i.Stage, Grant: g, Inventory: i.Inventory, Reservation: i.Reservation, PreviousReceipt: i.PreviousReceipt}
	v.Live = func() bool { return true }
	v.Limit = func(int64) error { return nil }
	v.Check = func() error { return nil }
	v.Observe = func() (pa.Witness, error) {
		c := pa.Control{ControllerLeaf: o.ControllerLeaf, Enrollment: o.Enrollment, Head: i.Head, Approval: pa.Approval{Grant: g}, Stage: i.Stage, PreviousReceipt: i.PreviousReceipt, Inventory: i.Inventory, Reservation: i.Reservation, UntilUnixMS: until}
		c.Request = pa.Challenge{Nonce: sum("nonce"), Phase: "after-intent", Stage: i.Stage, Head: i.Head, Enrollment: o.Enrollment, PreviousReceipt: i.PreviousReceipt}
		c.Request.Operation.Action = "park"
		return pa.Witness{Control: c, HostSignature: "checked", CustodySignature: "checked"}, nil
	}
	return x, s, i, v
}
func TestSourceConsumption(t *testing.T) {
	for _, fault := range []string{"ok", "old", "changed", "interrupted", "owner", "stale", "lost", "revoke", "cancel", "grant", "generation", "target"} {
		t.Run(fault, func(t *testing.T) {
			x, s, i, v := pinFixture()
			x.fault = fault
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner, e := NewIntake(ctx, IntakeReferences{s, x})
			if e != nil || owner.Ready(ctx, i.Assignment) != nil {
				t.Fatal("setup")
			}
			s.Originals[0].BindingBytes[0] = 'x'
			switch fault {
			case "cancel":
				cancel()
			case "grant":
				i.Grant.Original.ExpiresUnixMS++
			case "target":
				i.Assignment.Principal = "other"
			case "generation":
				x.pin.Generation = "10"
			}
			g, e := owner.Consume(t.Context(), i, v)
			if (e == nil) != (fault == "ok") || e == nil && g != i.Grant {
				t.Fatal("outcome")
			}
			if x.saved != nil && x.saved() {
				t.Fatal("veto escaped")
			}
			if fault == "ok" || fault == "lost" {
				if _, e = owner.Consume(t.Context(), i, v); e == nil || x.count != 1 {
					t.Fatal("repeated spend")
				}
			} else if x.count != 0 {
				t.Fatal("unexpected spend")
			}
		})
	}
}
func TestReferenceSelection(t *testing.T) {
	for _, fault := range []string{"expiry", "generation", "duplicate", "selector", "host", "binding", "nil"} {
		x, s, _, _ := pinFixture()
		switch fault {
		case "expiry":
			s.ExpiresUnixMS = 1
		case "generation":
			s.Generation = "09"
		case "duplicate":
			s.Originals = append(s.Originals, s.Originals[0])
			s.Selectors = append(s.Selectors, s.Selectors[0])
		case "selector":
			s.Selectors[0].Session = s.Selectors[0].Intake
		case "host":
			s.HostID = sum("other")
		case "binding":
			s.Originals[0].BindingBytes[0] = 'x'
		case "nil":
			x = nil
		}
		if _, e := NewIntake(t.Context(), IntakeReferences{s, x}); e == nil {
			t.Fatal(fault)
		}
		if _, e := NewContinuity(t.Context(), ContinuityReferences{s, x}); e == nil {
			t.Fatal(fault)
		}
	}
}
func TestSessionReferences(t *testing.T) {
	for _, fault := range []string{"ok", "revoke"} {
		x, s, i, v := pinFixture()
		x.fault = fault
		ctx := t.Context()
		owner, e := NewContinuity(ctx, ContinuityReferences{s, x})
		if e != nil || owner.Ready(ctx, i.Assignment) != nil {
			t.Fatal("owner")
		}
		i.Stage = "bind"
		i.Grant.Original.Action = "requeue"
		w, _ := v.Observe()
		w.Control.Stage = i.Stage
		w.Control.Request.Stage = i.Stage
		w.Control.Approval.Grant = i.Grant
		w.Control.Request.Operation.Action = "requeue"
		o, e := owner.Observe(ctx, i, w, sum("session"))
		if e != nil {
			t.Fatal(e)
		}
		e = owner.Bind(ctx, i, o, v.Live)
		if (e == nil) != (fault == "ok") || x.saved == nil || x.saved() {
			t.Fatal(fault)
		}
	}
}
