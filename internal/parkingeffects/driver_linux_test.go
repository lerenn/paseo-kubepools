//go:build linux

package parkingeffects

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	pa "github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
)

func sum(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }

type supplier struct {
	calls          []string
	fault          string
	spent, bound   bool
	nonce, receipt string
	veto           func() bool
}

func (s *supplier) Ready(context.Context, pa.Assignment) error {
	if s.fault == "missing" {
		return errHeld
	}
	return nil
}
func (s *supplier) Sign(context.Context, pa.Assignment, pa.Control) (string, error) {
	return "", errHeld
}
func (s *supplier) Step(ctx context.Context, a pa.Accepted, p pa.Permit) (string, error) {
	if a.Ready != nil || a.Step != nil || a.Park != nil || ctx.Err() != nil || !p.Live() || s.spent == (p.Stage == "capture") {
		return "", errHeld
	}
	s.calls = append(s.calls, p.Stage)
	if s.fault == p.Stage {
		return "", errHeld
	}
	return sum(p.Stage), nil
}
func (s *supplier) Unspent(ctx context.Context, i Intent, p pa.Permit) (pa.Grant, error) {
	if s.spent || i.Stage != "capture" || s.fault == "uncertain" || s.fault == "late" && len(s.calls) > 0 {
		return pa.Grant{}, errHeld
	}
	return i.Grant, nil
}
func (s *supplier) Consume(ctx context.Context, i Intent, p pa.Permit) (pa.Grant, error) {
	if s.spent || i.Stage == "checkpoint" && i.PreviousReceipt != sum("capture") || i.Stage == "reserve" && i.PreviousReceipt != sum("release") {
		return pa.Grant{}, errHeld
	}
	s.spent = true
	s.calls = append(s.calls, "spend")
	if s.fault == "spend" {
		return pa.Grant{}, errHeld
	}
	return i.Grant, nil
}
func (s *supplier) Current(ctx context.Context, i Intent, p pa.Permit) (pa.Grant, error) {
	if !s.spent || s.fault == "current" {
		return pa.Grant{}, errHeld
	}
	return i.Grant, nil
}
func (s *supplier) Observe(ctx context.Context, i Intent, w pa.Witness, nonce string) (Observation, error) {
	state := State{Session: sum("original"), Retirement: sum("retired"), Return: sum("request"), Writer: sum("writer"), Restore: sum("restore"), Quarantined: true}
	if s.bound {
		state.Binding, state.Native = sum("binding"), sum("native")
	}
	if i.Stage == "use" && s.fault == "drift" {
		state.Writer = sum("different")
	}
	if s.fault == "quarantine" {
		state.Quarantined = false
	}
	if s.fault == "restore-pin" {
		state.Restore = sum("other")
	}
	if s.fault == "challenge" {
		nonce = "stale"
	}
	if s.fault == "readback" && s.bound {
		state.Native = ""
	}
	until := time.Now().Add(time.Minute).UnixMilli()
	if s.fault == "deadline" {
		until = 1
	}
	return Observation{i, nonce, w.Control.Request.Nonce, state, until}, nil
}
func (s *supplier) Bind(ctx context.Context, i Intent, b Observation, veto func() bool) error {
	s.veto = veto
	if s.fault == "skip" {
		return nil
	}
	if !veto() || s.bound {
		return errHeld
	}
	s.bound = true
	s.calls = append(s.calls, "bind")
	if s.fault == "twice" {
		veto()
	}
	if s.fault == "loss" {
		return errHeld
	}
	return nil
}
func (s *supplier) acceptance(action string) pa.Accepted {
	armed := make(chan bool, 1)
	if s.fault != "unarmed" {
		armed <- true
	}
	close(armed)
	a := pa.Accepted{Ready: armed, Head: sum("accepted"), Enrollment: sum("enrollment"), Principal: "principal", Sandbox: "sandbox", Assignment: pa.Assignment{Principal: "principal"}}
	a.Grant.Original = pa.Projection{Action: action, ExpiresUnixMS: time.Now().Add(time.Minute).UnixMilli()}
	if action == "requeue" {
		s.receipt = sum("release")
	}
	a.Step = func(ctx context.Context, stage string, run func(pa.Permit) (string, error)) error {
		v := pa.Permit{Stage: stage, Head: sum(stage + "-intent"), Grant: a.Grant, Inventory: sum("inventory"), Reservation: sum("capacity"), PreviousReceipt: s.receipt}
		v.Live = func() bool { return ctx.Err() == nil && s.fault != "veto" }
		v.Limit = func(ms int64) error {
			if ms <= time.Now().UnixMilli() {
				return errHeld
			}
			return nil
		}
		v.Check = func() error { return ctx.Err() }
		v.Observe = func() (pa.Witness, error) {
			s.nonce = sum(s.nonce + "new")
			return pa.Witness{Control: pa.Control{Stage: stage, Head: v.Head, Enrollment: a.Enrollment, Request: pa.Challenge{Nonce: s.nonce, Phase: "after-intent"}, Approval: pa.Approval{Grant: a.Grant}, Inventory: v.Inventory, Reservation: v.Reservation, PreviousReceipt: v.PreviousReceipt}}, nil
		}
		if stage == "checkpoint" && s.fault == "lineage" {
			v.PreviousReceipt = sum("other")
		}
		if stage == "checkpoint" && s.fault == "inventory" {
			v.Inventory = sum("other")
		}
		if stage == "restore" && s.fault == "reservation" {
			v.Reservation = sum("other")
		}
		receipt, e := run(v)
		if e != nil || !digest(receipt) {
			return errHeld
		}
		if stage == "use" {
			s.calls = append(s.calls, "use")
		}
		s.receipt = receipt
		return nil
	}
	if action == "park" {
		a.Park = func(ctx context.Context, capture, checkpoint func(pa.Permit) (string, error)) error {
			if a.Step(ctx, "capture", capture) != nil {
				return errHeld
			}
			return a.Step(ctx, "checkpoint", checkpoint)
		}
	}
	return a
}
func TestDriver(t *testing.T) {
	for _, test := range []struct {
		action, fault string
		want          []string
	}{
		{"park", "", []string{"capture", "spend", "checkpoint", "retire", "release"}},
		{"park", "unarmed", nil}, {"park", "veto", nil}, {"park", "uncertain", nil},
		{"park", "capture", []string{"capture"}}, {"park", "late", []string{"capture"}}, {"park", "lineage", []string{"capture"}}, {"park", "inventory", []string{"capture"}},
		{"park", "spend", []string{"capture", "spend"}}, {"park", "current", []string{"capture", "spend"}},
		{"park", "checkpoint", []string{"capture", "spend", "checkpoint"}},
		{"park", "retire", []string{"capture", "spend", "checkpoint", "retire"}},
		{"requeue", "", []string{"spend", "reserve", "provision", "create", "restore", "bind", "use", "settle"}},
		{"requeue", "reservation", []string{"spend", "reserve", "provision", "create"}},
		{"requeue", "reserve", []string{"spend", "reserve"}},
	} {
		t.Run(test.action+"-"+test.fault, func(t *testing.T) {
			s := &supplier{fault: test.fault}
			d, e := New(t.Context(), Dependencies{s, s, s, s})
			if e != nil || d.Ready(t.Context(), pa.Assignment{}) != nil {
				t.Fatal("construction")
			}
			d.run(s.acceptance(test.action))
			if !slices.Equal(s.calls, test.want) {
				t.Fatalf("calls %v", s.calls)
			}
			if s.veto != nil && s.veto() {
				t.Fatal("escaped veto")
			}
		})
	}
}
func TestContinuityRefusals(t *testing.T) {
	for _, fault := range []string{"deadline", "twice", "skip", "quarantine", "drift", "challenge", "loss", "readback", "restore-pin"} {
		t.Run(fault, func(t *testing.T) {
			s := &supplier{fault: fault}
			d, _ := New(t.Context(), Dependencies{s, s, s, s})
			d.run(s.acceptance("requeue"))
			if !slices.Contains(s.calls, "restore") || slices.Contains(s.calls, "settle") {
				t.Fatal(s.calls)
			}
		})
	}
}
func TestDriverDependencies(t *testing.T) {
	s := &supplier{fault: "missing"}
	var absent *supplier
	for _, d := range []Dependencies{{}, {s, s, s, absent}, {s, s, nil, s}, {s, absent, s, s}, {absent, s, s, s}} {
		if _, e := New(t.Context(), d); e == nil {
			t.Fatal("dependency")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	d, _ := New(ctx, Dependencies{s, s, s, s})
	if d.Ready(ctx, pa.Assignment{}) == nil {
		t.Fatal("unready")
	}
	cancel()
	if d.Offer(t.Context(), s.acceptance("park")) == nil {
		t.Fatal("shutdown")
	}
}

func TestDriverDrain(t *testing.T) {
	s := &supplier{}
	d, e := New(t.Context(), Dependencies{s, s, s, s})
	if e != nil {
		t.Fatal(e)
	}
	a := s.acceptance("requeue")
	entered := make(chan struct{})
	left := make(chan struct{})
	a.Step = func(ctx context.Context, _ string, _ func(pa.Permit) (string, error)) error {
		close(entered)
		<-ctx.Done()
		close(left)
		return errHeld
	}
	if e := d.Offer(t.Context(), a); e != nil {
		t.Fatal(e)
	}
	<-entered
	if d.Close() != nil || d.Offer(t.Context(), a) == nil {
		t.Fatal("closed")
	}
	select {
	case <-left:
	default:
		t.Fatal("worker survived close")
	}
}
