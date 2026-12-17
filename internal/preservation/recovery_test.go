package preservation

import (
	"bytes"
	"encoding/json"
	"testing"
)

func observation(c cursor) event {
	in := synthetic(c.At)
	e := event{Expected: c}
	switch c.Stage {
	case retiring, parked:
		e.Retirement = retirementProof{
			At: c.At, RouteAuthorized: true, BindingExclusive: true, PodGone: true, WriterStopped: true, SessionRetired: true,
			Detached: in.Volumes,
		}
		if c.Stage == parked {
			e.ReturnRequested, e.NewPodUID = true, "pod-b"
		}
	default:
		e.Observed = in
	}
	return e
}

func saved(t *testing.T, l *ledger) []byte {
	t.Helper()
	data, err := json.Marshal(l.record)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func restart(t *testing.T, l *ledger) {
	t.Helper()
	// Discard all in-memory state before the next leader reads the journal.
	data := saved(t, l)
	l.record = record{}
	if err := json.Unmarshal(data, &l.record); err != nil {
		t.Fatal(err)
	}
	l.Cursor.At.Epoch++
}

func reject(t *testing.T, l *ledger, e event) {
	t.Helper()
	before := saved(t, l)
	if l.advance(e) || !bytes.Equal(before, saved(t, l)) {
		t.Fatalf("unsafe transition at %s", e.Expected.Stage)
	}
}

var boundaries = []stage{resident, sealed, retiring, parked, restoring, verified, ready}

func atStage(t *testing.T, profile string, s stage) *ledger {
	t.Helper()
	l := newLedger(initial(profile))
	for _, next := range boundaries {
		if l.read().Stage != next {
			t.Fatalf("want %s", next)
		}
		if next == s {
			return l
		}
		if !l.advance(observation(l.read())) {
			t.Fatalf("stuck at %s", next)
		}
	}
	t.Fatal("unknown stage")
	return nil
}

func TestRestartAndLostAcknowledgements(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		t.Run(profile, func(t *testing.T) {
			l := newLedger(initial(profile))
			var history []event
			for _, s := range boundaries {
				if l.read().Stage != s {
					t.Fatalf("expected %s", s)
				}
				// Lose every reply. Redelivery before and after a leader change
				// must be harmless, even for the final binding.
				for _, old := range history {
					reject(t, l, old)
				}
				stale := observation(l.read())
				restart(t, l)
				reject(t, l, stale)
				for _, old := range history {
					reject(t, l, old)
				}
				switch s {
				case resident, sealed, retiring:
					if l.Writer != "pod-a" || l.Allocations != 0 {
						t.Fatal("lost original writer")
					}
				case parked:
					if l.Writer != "" || l.Allocations != 0 {
						t.Fatal("unsolicited return")
					}
				case restoring, verified:
					if l.Writer != "" || l.Allocations != 1 {
						t.Fatal("premature writer")
					}
				case ready:
					if l.Writer != "pod-b" || l.Allocations != 1 {
						t.Fatal("duplicate return")
					}
					reject(t, l, observation(l.read()))
					return
				}
				e := observation(l.read())
				if !l.advance(e) {
					t.Fatalf("blocked at %s", s)
				}
				history = append(history, e)
			}
		})
	}
}

func TestBarrierLossInvalidatesCycle(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		for _, s := range boundaries {
			t.Run(profile+"/"+string(s), func(t *testing.T) {
				l := atStage(t, profile, s)
				prior := observation(l.read())
				l.barrier(false)
				restart(t, l)
				reject(t, l, observation(l.read()))
				l.barrier(true)
				reject(t, l, prior)
				reject(t, l, observation(l.read()))
				restart(t, l)
				reject(t, l, observation(l.read()))
			})
		}
	}
}

func TestFenceAndDemandAtEveryBoundary(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		t.Run(profile, func(t *testing.T) {
			for _, s := range boundaries {
				t.Run(string(s), func(t *testing.T) {
					l := atStage(t, profile, s)
					for _, drift := range []func(*Cut){
						func(c *Cut) { c.Workspace += "-other" },
						func(c *Cut) { c.Owner += "-other" },
						func(c *Cut) { c.Profile += "-other" },
						func(c *Cut) { c.Generation++ },
						func(c *Cut) { c.Epoch-- },
						func(c *Cut) { c.Revision-- },
						func(c *Cut) { c.Route += "-other" },
						func(c *Cut) { c.PodUID += "-other" },
					} {
						c := l.read()
						drift(&c.At)
						reject(t, l, observation(c))
						e := observation(c)
						e.Expected = l.read()
						reject(t, l, e)
					}
					l.demand()
					restart(t, l)
					reject(t, l, observation(l.read()))
				})
			}
		})
	}
}

func TestRetirementProof(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		t.Run(profile, func(t *testing.T) {
			for _, s := range []stage{retiring, parked} {
				l := atStage(t, profile, s)
				for _, change := range []func(*retirementProof){
					func(p *retirementProof) { p.RouteAuthorized = false },
					func(p *retirementProof) { p.BindingExclusive = false },
					func(p *retirementProof) { p.PodGone = false },
					func(p *retirementProof) { p.WriterStopped = false },
					func(p *retirementProof) { p.SessionRetired = false },
					func(p *retirementProof) { p.At.PodUID = "other" },
					func(p *retirementProof) { p.At.Epoch-- },
				} {
					e := observation(l.read())
					change(&e.Retirement)
					reject(t, l, e)
				}
				for name := range l.Original.Volumes {
					e := observation(l.read())
					group := e.Retirement.Detached
					v := group[name]
					delete(group, name)
					reject(t, l, e)
					v.At.Epoch--
					group[name] = v
					reject(t, l, e)
					v.At.Epoch++
					v.Value.ClaimUID += "-replacement"
					group[name] = v
					reject(t, l, e)
				}
			}
			l := atStage(t, profile, parked)
			e := observation(l.read())
			e.ReturnRequested = false
			reject(t, l, e)
			e.ReturnRequested = true
			for _, id := range []string{"", l.read().At.PodUID} {
				e.NewPodUID = id
				reject(t, l, e)
			}
		})
	}
}

func TestOriginalCheckpointRequired(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		t.Run(profile, func(t *testing.T) {
			for _, s := range []stage{sealed, restoring, verified} {
				t.Run(string(s), func(t *testing.T) {
					l := atStage(t, profile, s)
					restart(t, l)
					for key := range l.Original.State {
						e := observation(l.read())
						e.Observed.State[key] = Evidence[Fingerprint]{e.Expected.At, digest("different")}
						reject(t, l, e)
					}
					for name := range l.Original.Volumes {
						e := observation(l.read())
						v := e.Observed.Volumes[name]
						v.Value.PVUID += "-replacement"
						e.Observed.Volumes[name] = v
						reject(t, l, e)
						delete(e.Observed.Volumes, name)
						reject(t, l, e)
					}
					for name := range l.Original.Mounts {
						e := observation(l.read())
						m := e.Observed.Mounts[name]
						m.Value.Source += "-other"
						e.Observed.Mounts[name] = m
						reject(t, l, e)
					}
					e := observation(l.read())
					e.Observed.Processes["direct-exec"] = Evidence[string]{e.Expected.At, "active"}
					reject(t, l, e)
					e = observation(l.read())
					e.Observed.SessionRestorable = false
					reject(t, l, e)
					// A partial journal or changed authority cannot adopt this cycle.
					l.Cursor.At.Owner = "other"
					reject(t, l, observation(l.read()))
					l.Cursor.At.Owner = l.Original.At.Owner
					delete(l.Original.State, "session-id")
					reject(t, l, observation(l.read()))
				})
			}
			l := newLedger(initial(profile))
			e := observation(l.read())
			if !l.advance(e) {
				t.Fatal("seal failed")
			}
			delete(e.Observed.State, "session-id")
			if !l.advance(observation(l.read())) {
				t.Fatal("caller mutated the checkpoint")
			}
		})
	}
}

func TestConcurrentRequests(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		t.Run(profile, func(t *testing.T) {
			for _, s := range []stage{sealed, retiring, parked, restoring, verified} {
				l := atStage(t, profile, s)
				c := l.read()
				start := make(chan struct{})
				results := make(chan bool, 16)
				for i := range cap(results) {
					e := observation(c)
					if s == parked && i%2 == 0 {
						e.NewPodUID = "pod-c"
					}
					go func() { <-start; results <- l.advance(e) }()
				}
				close(start)
				wins := 0
				for range cap(results) {
					if <-results {
						wins++
					}
				}
				if wins != 1 || l.Allocations > 1 {
					t.Fatalf("%s had %d winners", s, wins)
				}
			}

			// Both serial orders of late demand against retirement intent.
			for _, first := range []bool{true, false} {
				l := atStage(t, profile, sealed)
				e := observation(l.read())
				if first {
					l.demand()
					reject(t, l, e)
				} else {
					if !l.advance(e) {
						t.Fatal("intent failed")
					}
					l.demand()
				}
				restart(t, l)
				reject(t, l, observation(l.read()))
				if l.Writer != "pod-a" || l.Allocations != 0 {
					t.Fatal("late demand lost fence")
				}
			}
		})
	}
}
