//go:build linux

package parkingauthority

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type staleHost struct {
	*fakeOwner
	stage, phase, revision string
}

func (h *staleHost) Within(ctx context.Context, a Assignment, fn func(Fence) error) error {
	return h.fakeOwner.Within(ctx, a, func(Fence) error { return fn(h) })
}
func (h *staleHost) Read(ctx context.Context, q Challenge) (Control, string, error) {
	c, s, e := h.fakeOwner.Read(ctx, q)
	if q.Stage == h.stage && q.Phase == h.phase {
		c.Revision = h.revision
		s = h.f.sign(h.f.target.a.HostKey, "parking.host.v1", c)
	}
	return c, s, e
}
func TestConsumedRevision(t *testing.T) {
	for _, test := range []string{"capture", "checkpoint", "retire", "reserve", "provision", "after-intent", "after-done", "status", "startup", "prior"} {
		t.Run(test, func(t *testing.T) {
			f := makeFixture(t)
			ctx := t.Context()
			h := &staleHost{fakeOwner: &fakeOwner{f: f}}
			p, e := enroll(f.cfg)
			must(t, e)
			services := Services{h, h, h}
			must(t, p.start(ctx, services))
			target := p.targets[f.target.pair]
			op := f.c.Approval.Grant.operation()
			must(t, target.Apply(ctx, op))
			a := h.accepted
			require(t, <-a.Ready)
			positive := func(p Permit) (string, error) { return sum(p.Stage), nil }
			calls := 0
			unexpected := func(v Permit) (string, error) { calls++; return sum(v.Stage), nil }
			h.revision = op.ExpectedRevision
			if test != "capture" && test != "after-intent" && test != "after-done" && test != "checkpoint" {
				must(t, a.Park(ctx, positive, positive))
			}
			if test == "reserve" || test == "provision" || test == "prior" {
				must(t, a.Step(ctx, "retire", positive))
				must(t, a.Step(ctx, "release", positive))
				f.c.Revision = sum("new")
				f.propose("requeue", "human")
				must(t, target.Apply(ctx, f.c.Approval.Grant.operation()))
				a = h.accepted
				require(t, <-a.Ready)
				if test != "prior" {
					h.revision = a.Grant.Original.ExpectedRevision
				}
				if test == "provision" {
					must(t, a.Step(ctx, "reserve", positive))
				}
			}
			path := filepath.Join(f.target.a.Directory, "intake")
			before, e := os.ReadFile(path)
			must(t, e)
			h.stage, h.phase = test, "current"
			switch test {
			case "after-intent", "after-done":
				h.stage, h.phase = "capture", test
				e = a.Park(ctx, positive, unexpected)
			case "capture":
				e = a.Park(ctx, unexpected, unexpected)
			case "checkpoint":
				e = a.Park(ctx, positive, unexpected)
			case "prior":
				h.stage = "reserve"
				e = a.Step(ctx, "reserve", unexpected)
			case "status":
				_, e = target.Lookup(ctx, op.ID)
			case "startup":
				cold, err := enroll(f.cfg)
				must(t, err)
				e = cold.start(ctx, services)
			default:
				e = a.Step(ctx, test, unexpected)
			}
			require(t, e != nil && calls == 0)
			after, e := os.ReadFile(path)
			must(t, e)
			if test != "after-intent" && test != "after-done" && test != "checkpoint" {
				require(t, bytes.Equal(before, after))
			}
		})
	}
}

type delayedFence struct {
	*fakeOwner
	block func()
}

func (f *delayedFence) Live() bool {
	if f.block != nil {
		b := f.block
		f.block = nil
		b()
	}
	return true
}
func TestLastVeto(t *testing.T) {
	for _, why := range []string{"caller", "service", "expiry", "positive"} {
		t.Run(why, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			life := newLifetime(t.Context())
			defer life.stop()
			f := &delayedFence{}
			x := &section{target: Target{life: life}, active: true, until: time.Now().Add(time.Hour).UnixMilli(), fence: f}
			f.block = func() {
				switch why {
				case "caller":
					cancel()
				case "service":
					life.cancel()
				case "expiry":
					time.Sleep(50 * time.Millisecond)
				}
			}
			if why == "expiry" {
				x.until = time.Now().Add(25 * time.Millisecond).UnixMilli()
			}
			require(t, x.live(ctx) == (why == "positive"))
		})
	}
}

type slowHost struct {
	*delayedFence
	during              func()
	signCalls, observed int
}

func (h *slowHost) Within(ctx context.Context, a Assignment, fn func(Fence) error) error {
	return h.fakeOwner.Within(ctx, a, func(Fence) error { return fn(h) })
}
func (h *slowHost) Sign(ctx context.Context, a Assignment, c Control) (string, error) {
	h.signCalls++
	if h.during != nil {
		h.block = h.during
	}
	if _, _, ok := HeldHost(ctx); !ok {
		return "", errHeld
	}
	h.observed++
	return h.fakeOwner.Sign(ctx, a, c)
}
func TestDelayedSignature(t *testing.T) {
	for _, why := range []string{"before", "inside", "expired", "positive"} {
		t.Run(why, func(t *testing.T) {
			f := makeFixture(t)
			h := &slowHost{delayedFence: &delayedFence{fakeOwner: &fakeOwner{f: f, held: true}}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			x := &section{target: f.target, active: true, head: f.c.Head, fence: h}
			x.target.life = newLifetime(t.Context())
			defer x.target.life.stop()
			x.target.services = &Services{h, h, h}
			switch why {
			case "before":
				h.block = cancel
			case "inside":
				h.during = cancel
			case "expired":
				x.until = time.Now().Add(25 * time.Millisecond).UnixMilli()
				h.during = func() { time.Sleep(50 * time.Millisecond) }
			}
			_, e := x.countersign(ctx, f.c, f.sign(f.target.a.HostKey, "parking.host.v1", f.c))
			require(t, (e == nil) == (why == "positive") && (h.observed > 0) == (why == "positive"))
			require(t, (why == "before") == (h.signCalls == 0))
		})
	}
}
func TestDelayedSink(t *testing.T) {
	for _, why := range []string{"cancel", "expiry", "lifetime", "positive"} {
		t.Run(why, func(t *testing.T) {
			f := makeFixture(t)
			h := &slowHost{delayedFence: &delayedFence{fakeOwner: &fakeOwner{f: f}}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			life := newLifetime(t.Context())
			defer life.stop()
			p, e := enroll(f.cfg)
			must(t, e)
			must(t, p.startWith(life, Services{h, h, h}))
			target := p.targets[f.target.pair]
			must(t, target.Apply(ctx, f.c.Approval.Grant.operation()))
			a := h.accepted
			require(t, <-a.Ready)
			path := filepath.Join(f.target.a.Directory, "intake")
			writes := 0
			var before []byte
			e = a.Park(ctx, func(v Permit) (string, error) {
				var err error
				before, err = os.ReadFile(path)
				must(t, err)
				switch why {
				case "cancel":
					h.block = cancel
				case "lifetime":
					h.block = life.cancel
				case "expiry":
					must(t, v.Limit(time.Now().Add(70*time.Millisecond).UnixMilli()))
					h.block = func() { time.Sleep(100 * time.Millisecond) }
				}
				if !v.Live() {
					return "", errHeld
				}
				writes++
				return sum("capture"), nil
			}, func(p Permit) (string, error) { writes++; return sum("checkpoint"), nil })
			if why == "positive" {
				require(t, e == nil && writes == 2)
				return
			}
			after, err := os.ReadFile(path)
			must(t, err)
			require(t, e != nil && writes == 0 && before != nil && bytes.Equal(before, after))
		})
	}
}
