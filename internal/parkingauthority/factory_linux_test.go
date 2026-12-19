//go:build linux

package parkingauthority

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFactory(t *testing.T) {
	for _, test := range []string{"accept", "read-only", "missing", "generation", "invalid-credentials", "unknown-field", "partial", "typed-nil", "failed", "canceled"} {
		t.Run(test, func(t *testing.T) {
			f, _ := secureFixture(t)
			o := &fakeOwner{f: f}
			path := filepath.Join(t.TempDir(), "configuration")
			// An occupied loopback address makes startup terminate after assembly.
			l, e := net.Listen("tcp", "127.0.0.1:0")
			must(t, e)
			defer l.Close()
			f.cfg.Listen = l.Addr().String()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := 1
			switch test {
			case "generation":
				f.cfg.Assignments[0].Generation = "01"
				want = 0
			case "read-only":
				f.cfg.Mode = "read-only"
				want = 0
			case "invalid-credentials":
				f.cfg.TLSDir = t.TempDir()
				want = 0
			case "missing", "unknown-field":
				want = 0
			case "canceled":
				cancel()
				want = 0
			}
			raw := encoded(f.cfg)
			if test == "unknown-field" {
				raw = append(raw[:len(raw)-1], []byte(`,"unknown":true}`)...)
			}
			must(t, os.WriteFile(path, raw, 0600))
			count := 0
			var retained context.Context
			build := func(lifetime context.Context) (Services, error) {
				count++
				retained = lifetime
				require(t, lifetime.Err() == nil)
				switch test {
				case "partial":
					return Services{Host: o}, nil
				case "typed-nil":
					return Services{Host: o, Custody: o, Effects: (*fakeOwner)(nil)}, nil
				case "failed":
					return o.services(), errHeld
				}
				return o.services(), nil
			}
			if test == "missing" {
				build = nil
			}
			e = RunWithFactory(ctx, path, build)
			require(t, e != nil && count == want)
			require(t, (o.decisions != nil) == (test == "accept"))
			if retained != nil {
				require(t, retained.Err() != nil)
			}
		})
	}
}
func TestGeneration(t *testing.T) {
	f := makeFixture(t)
	for _, s := range []string{"", "0", "01", "-1", "+1", "1.0", "1e2", "18446744073709551616", "other"} {
		f.cfg.Assignments[0].Generation = s
		_, e := enroll(f.cfg)
		require(t, e != nil)
	}
	for _, s := range []string{"1", "9007199254740993", "18446744073709551615"} {
		f.cfg.Assignments[0].Generation = s
		p, e := enroll(f.cfg)
		must(t, e)
		a := p.targets[f.target.pair]
		v := f.c.Approval.Grant.Original
		v.AssignmentGeneration = s
		require(t, a.validProjection(v))
	}
}

type scopeOwner struct {
	*fakeOwner
	retained context.Context
}

func (o *scopeOwner) Sign(ctx context.Context, a Assignment, c Control) (string, error) {
	v, s, ok := HeldHost(ctx)
	if !ok || v != c || !signature(a.HostKey, "parking.host.v1", v, s) {
		return "", errHeld
	}
	o.retained = ctx
	return o.fakeOwner.Sign(ctx, a, c)
}
func TestPermitScope(t *testing.T) {
	for _, why := range []string{"closed", "expiry", "binding", "fence"} {
		t.Run(why, func(t *testing.T) {
			f := makeFixture(t)
			o := &scopeOwner{fakeOwner: &fakeOwner{f: f}}
			ctx := t.Context()
			p, e := enroll(f.cfg)
			must(t, e)
			must(t, p.start(ctx, Services{o, o, o}))
			target := p.targets[f.target.pair]
			must(t, target.Apply(ctx, f.c.Approval.Grant.operation()))
			require(t, <-o.accepted.Ready)
			_, _, ok := HeldHost(o.retained)
			require(t, !ok)
			var late Permit
			e = o.accepted.Park(ctx, func(v Permit) (string, error) {
				late = v
				w, e := v.Observe()
				must(t, e)
				again, e := v.Observe()
				must(t, e)
				require(t, w.Control.Head == v.Head && w.Control.Request.Phase == "after-intent" && w.Control.Request.Nonce != again.Control.Request.Nonce)
				switch why {
				case "expiry":
					must(t, v.Limit(time.Now().Add(150*time.Millisecond).UnixMilli()))
					must(t, v.Limit(time.Now().Add(time.Hour).UnixMilli()))
					time.Sleep(170 * time.Millisecond)
				case "binding":
					must(t, os.WriteFile(filepath.Join(f.target.a.Directory, "binding"), []byte("altered"), 0600))
				case "fence":
					o.failed = "veto"
				}
				require(t, v.Live() == (why == "closed"))
				return sum("physical"), nil
			}, func(p Permit) (string, error) { return sum("checkpoint"), nil })
			require(t, (e == nil) == (why == "closed"))
			_, e = late.Observe()
			require(t, e != nil && !late.Live() && late.Limit(f.c.UntilUnixMS) != nil && late.Check() != nil)
			_, _, ok = HeldHost(o.retained)
			require(t, !ok)
		})
	}
}

type countedHost struct {
	*fakeOwner
	sections int
}

func (c *countedHost) Within(ctx context.Context, a Assignment, fn func(Fence) error) error {
	c.sections++
	return c.fakeOwner.Within(ctx, a, fn)
}
func TestParkExclusion(t *testing.T) {
	for _, fault := range []string{"complete", "capture", "cutoff", "checkpoint", "after-done"} {
		t.Run(fault, func(t *testing.T) {
			f := makeFixture(t)
			ctx := t.Context()
			h := &countedHost{fakeOwner: &fakeOwner{f: f}}
			p, e := enroll(f.cfg)
			must(t, e)
			must(t, p.start(ctx, Services{h, h, h}))
			target := p.targets[f.target.pair]
			must(t, target.Apply(ctx, f.c.Approval.Grant.operation()))
			a := h.accepted
			require(t, <-a.Ready)
			initial := h.sections
			reached := false
			capture := func(p Permit) (string, error) {
				require(t, h.sections == initial+1 && h.held && p.Stage == "capture" && p.Live())
				if fault == "capture" {
					return "", errHeld
				}
				if fault == "cutoff" {
					must(t, p.Limit(time.Now().Add(400*time.Millisecond).UnixMilli()))
				}
				if fault == "after-done" {
					h.failed = fault
				}
				return sum("verified"), nil
			}
			checkpoint := func(p Permit) (string, error) {
				reached = true
				require(t, h.sections == initial+1 && h.held && p.Stage == "checkpoint" && p.PreviousReceipt == sum("verified"))
				if fault == "cutoff" {
					time.Sleep(420 * time.Millisecond)
					require(t, !p.Live())
				}
				if fault == "checkpoint" {
					return "", errHeld
				}
				return sum("committed"), nil
			}
			e = a.Park(ctx, capture, checkpoint)
			require(t, (e == nil) == (fault == "complete") && h.sections == initial+1 && !h.held)
			if fault == "capture" || fault == "after-done" {
				require(t, !reached)
			}
			require(t, a.Park(ctx, capture, checkpoint) != nil)
			if e != nil {
				require(t, a.Step(ctx, "retire", func(Permit) (string, error) { t.Fatal("loss"); return "", nil }) != nil)
			}
		})
	}
}
