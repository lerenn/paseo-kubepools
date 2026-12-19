//go:build linux

package parkingauthority

import (
	"bytes"
	"context"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
	"os"
	"path/filepath"
	"testing"
)

type fakeOwner struct {
	f         *fixture
	decisions Decisions
	accepted  Accepted
	offers    int
	held      bool
	failed    string
}

func (o *fakeOwner) services() Services                         { return Services{o, o, o} }
func (o *fakeOwner) Start(_ context.Context, d Decisions) error { o.decisions = d; return nil }
func (o *fakeOwner) Ready(context.Context, Assignment) error {
	if o.failed == "ready" {
		return errHeld
	}
	return nil
}
func (o *fakeOwner) Within(_ context.Context, a Assignment, fn func(Fence) error) error {
	if o.held || a != o.f.target.a {
		return errHeld
	}
	o.held = true
	defer func() { o.held = false }()
	return fn(o)
}
func (o *fakeOwner) Live() bool { return o.held && o.failed != "veto" }
func (o *fakeOwner) Read(_ context.Context, q Challenge) (Control, string, error) {
	c := o.f.c
	c.Stage = q.Stage
	c.Head = q.Head
	c.PreviousReceipt = q.PreviousReceipt
	c.Request = q
	if q.Phase == "after-accept" || q.Head != q.Enrollment && q.Stage != "requeue" && q.Stage != "projection" {
		c.Revision = sum("current-" + c.Approval.Grant.Original.Action)
	}
	if q.Stage == "projection" {
		c.Proposal = c.Approval.Grant.Original
		c.Proposal.Challenge = q.ProjectionNonce
		c.Approval = Approval{}
	}
	if o.failed == q.Phase {
		c.Request.Nonce = sum("stale")
	}
	if o.failed == "epoch" {
		c.LeaderEpoch = "2"
	}
	return c, o.f.sign(o.f.target.a.HostKey, "parking.host.v1", c), nil
}
func (o *fakeOwner) Sign(_ context.Context, a Assignment, c Control) (string, error) {
	if o.failed == "custody" || !o.held {
		return "", errHeld
	}
	return o.f.sign(a.CustodyKey, "parking.custody.v1", c), nil
}
func (o *fakeOwner) Offer(_ context.Context, a Accepted) error {
	if o.held {
		return errHeld
	}
	o.offers++
	o.accepted = a
	if o.failed == "lost" {
		return errHeld
	}
	return nil
}
func TestServices(t *testing.T) {
	f, _ := secureFixture(t)
	ctx := t.Context()
	o := &fakeOwner{f: f}
	_, e := NewServer(f.cfg)
	require(t, e != nil)
	for _, s := range []Services{{Host: o}, {Host: o, Custody: o}, {Host: (*fakeOwner)(nil), Custody: o, Effects: o}} {
		_, e = NewServerWithServices(f.cfg, s)
		require(t, e != nil)
	}
	o.failed = "ready"
	_, e = NewServerWithServices(f.cfg, o.services())
	require(t, e != nil)
	o.failed = ""
	f.cfg.Mode = "read-only"
	_, e = NewServer(f.cfg)
	must(t, e)
	f.cfg.Mode = "accept"
	p, e := enroll(f.cfg)
	must(t, e)
	must(t, p.start(ctx, o.services()))
	target := p.targets[f.target.pair]
	op := f.c.Approval.Grant.operation()
	projection, e := o.decisions.ReadManualDecision(ctx, target.pair.principal, target.pair.sandbox, f.c.Approval.Grant.Original.Challenge, op)
	must(t, e)
	require(t, projection == f.c.Approval.Grant.Original)
	must(t, target.Apply(ctx, op))
	a := o.accepted
	require(t, <-a.Ready)
	require(t, a.Grant == f.c.Approval.Grant && a.Head != a.Enrollment && o.offers == 1)
	require(t, target.Apply(ctx, op) != nil && o.offers == 1)
	require(t, a.Step(ctx, "checkpoint", func(Permit) (string, error) { t.Fatal("bypass"); return "", nil }) != nil)
	var prior Permit
	must(t, a.Park(ctx, func(v Permit) (string, error) {
		require(t, v.Stage == "capture" && v.PreviousReceipt == "" && v.Live() && o.held)
		prior = v
		return sum("capture"), nil
	}, func(v Permit) (string, error) {
		require(t, !prior.Live() && v.Stage == "checkpoint" && v.PreviousReceipt == sum("capture") && v.Live() && o.held)
		return sum("checkpoint"), nil
	}))
	for _, stage := range []string{"retire", "release"} {
		must(t, a.Step(ctx, stage, func(v Permit) (string, error) {
			require(t, v.Stage == stage && v.Head != a.Head && v.Grant == a.Grant && v.Live() && o.held)
			must(t, v.Check())
			return sum(stage), nil
		}))
	}
	f.c.Revision = sum("new")
	f.propose("requeue", "human")
	must(t, target.Apply(ctx, f.c.Approval.Grant.operation()))
	require(t, o.offers == 2)
	for _, stage := range []string{"reserve", "provision", "create", "restore", "bind", "use", "settle"} {
		must(t, o.accepted.Step(ctx, stage, func(v Permit) (string, error) {
			require(t, v.Stage == stage && v.Live() && v.Grant != a.Grant)
			return sum(stage), nil
		}))
	}
	path := filepath.Join(f.target.a.Directory, "intake")
	saved, e := os.ReadFile(path)
	must(t, e)
	require(t, bytes.Count(saved, []byte{'\n'}) == 25 && len(saved) <= maxJournal)
	p, e = enroll(f.cfg)
	must(t, e)
	o = &fakeOwner{f: f}
	must(t, p.start(ctx, o.services()))
	target = p.targets[f.target.pair]
	for _, q := range []parking.Operation{op, f.c.Approval.Grant.operation()} {
		s, e := target.Lookup(ctx, q.ID)
		must(t, e)
		require(t, *s.Operation == q)
	}
	require(t, o.offers == 0)
	again, e := os.ReadFile(path)
	must(t, e)
	require(t, bytes.Equal(saved, again))
	for _, test := range []string{"partial", "overrun", "excess-bytes", "dangling-intent"} {
		t.Run(test, func(t *testing.T) {
			bad := bytes.Clone(saved)
			switch test {
			case "partial":
				bad = bad[:len(bad)-1]
			case "overrun":
				bad = append(bad, []byte("{}\n")...)
			case "excess-bytes":
				bad = append(bad, bytes.Repeat([]byte{'a'}, maxJournal-len(saved))...)
				bad = append(bad, '\n')
			case "dangling-intent":
				bad = bad[:bytes.LastIndexByte(bad[:len(bad)-1], '\n')+1]
			}
			must(t, os.WriteFile(path, bad, 0600))
			_, err := target.Lookup(t.Context(), op.ID)
			require(t, err != nil && target.Apply(t.Context(), op) != nil && o.offers == 0)
			got, e := os.ReadFile(path)
			must(t, e)
			require(t, bytes.Equal(got, bad))
		})
	}
}
func TestServicesUncertain(t *testing.T) {
	for _, fault := range []string{"current", "after-accept", "after-intent", "after-done", "lost", "veto", "epoch", "custody"} {
		t.Run(fault, func(t *testing.T) {
			f := makeFixture(t)
			o := &fakeOwner{f: f}
			ctx := t.Context()
			p, e := enroll(f.cfg)
			must(t, e)
			must(t, p.start(ctx, o.services()))
			target := p.targets[f.target.pair]
			if fault != "after-intent" && fault != "after-done" {
				o.failed = fault
			}
			op := f.c.Approval.Grant.operation()
			e = target.Apply(ctx, op)
			if fault == "after-intent" || fault == "after-done" {
				must(t, e)
				o.failed = fault
				calls := 0
				run := func(Permit) (string, error) { calls++; return sum("done"), nil }
				require(t, o.accepted.Park(ctx, run, run) != nil)
				o.failed = ""
				require(t, o.accepted.Park(ctx, run, run) != nil)
				require(t, fault == "after-done" && calls == 1 || fault == "after-intent" && calls == 0)
			} else {
				require(t, e != nil)
			}
			if fault == "lost" {
				require(t, !<-o.accepted.Ready)
				require(t, o.accepted.Step(ctx, "checkpoint", func(Permit) (string, error) { t.Fatal("expired callback"); return "", nil }) != nil)
			}
			count := o.offers
			if fault == "lost" || fault == "after-accept" {
				o.failed = ""
				require(t, target.Apply(ctx, op) != nil)
				_, e = target.Lookup(ctx, op.ID)
				must(t, e)
			}
			require(t, count == o.offers && o.offers <= 1)
		})
	}
}
