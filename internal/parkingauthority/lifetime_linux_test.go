//go:build linux

package parkingauthority

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestStoppedCapabilities(t *testing.T) {
	for _, test := range []string{"close", "shutdown", "retire", "during", "cancel", "factory"} {
		t.Run(test, func(t *testing.T) {
			f, _ := secureFixture(t)
			host := &fakeOwner{f: f}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			life := newLifetime(parent)
			var srv *Server
			if test == "factory" || test == "cancel" {
				raw, e := newServer(life, f.cfg, Services{}, func(context.Context) (Services, error) { return host.services(), nil })
				must(t, e)
				srv = &Server{raw, life}
			} else {
				var e error
				srv, e = NewServerWithServices(f.cfg, host.services())
				must(t, e)
			}
			defer srv.Close()
			target := host.decisions.(decisionReader).p.targets[f.target.pair]
			ctx := t.Context()
			op := f.c.Approval.Grant.operation()
			must(t, target.Apply(ctx, op))
			a := host.accepted
			require(t, <-a.Ready)
			path := filepath.Join(f.target.a.Directory, "intake")
			read := func() []byte { b, e := os.ReadFile(path); must(t, e); return b }
			ok := func(p Permit) (string, error) { return sum(p.Stage), nil }
			never := func(p Permit) (string, error) { t.Fatal("stopped callback"); return "", nil }
			if test == "retire" || test == "factory" {
				must(t, a.Park(ctx, ok, ok))
			}
			if test == "during" {
				done := make(chan error, 1)
				var before []byte
				e := a.Park(ctx, func(p Permit) (string, error) {
					before = read()
					go func() { done <- srv.Close() }()
					<-srv.life.ctx.Done()
					require(t, !p.Live() && p.Check() != nil)
					_, err := p.Observe()
					require(t, err != nil)
					return sum("late"), nil
				}, never)
				require(t, e != nil)
				must(t, <-done)
				require(t, bytes.Equal(before, read()))
			}
			before := read()
			switch test {
			case "factory", "cancel":
				cancel()
				life.stop()
			case "shutdown":
				must(t, srv.Shutdown(ctx))
			default:
				must(t, srv.Close())
			}
			fresh := context.Background()
			require(t, a.Park(fresh, never, never) != nil && a.Step(fresh, "retire", never) != nil)
			_, e := host.decisions.ReadManualDecision(fresh, a.Principal, a.Sandbox, a.Grant.Original.Challenge, op)
			require(t, e != nil && target.Apply(fresh, op) != nil)
			_, e = target.Lookup(fresh, op.ID)
			require(t, e != nil && bytes.Equal(before, read()))
		})
	}
}
