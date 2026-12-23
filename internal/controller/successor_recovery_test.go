package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/httpstream"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

// Exercise real admission and cleanup paths with no stream or cluster.
type recoveryClient struct {
	*relaunchAPI
	forwards int
}

func (a *recoveryClient) OpenPortForward(context.Context, string) (httpstream.Connection, error) {
	a.forwards++
	return nil, errors.New("unexpected port forward")
}

func TestRejectedSuccessor(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, drift := range []string{"inode", "replaced", "claim"} {
			for _, op := range []string{"status", "failed-status", "failed-put", "stop", "failure-sweep", "idle-sweep", "exec", "forward", "work", "finalizer", "recovery"} {
				t.Run(fmt.Sprintf("warm-%t/%s/%s", warm, drift, op), func(t *testing.T) {
					ctx := t.Context()
					f, a := relaunchFixture(t, parkingPool)
					f.launch(t)
					original, _, err := f.c.parkingRecord(f.name)
					if err != nil {
						t.Fatal(err)
					}
					stopWriter(t, f)
					if warm {
						standby(t, f)
					}
					path := filepath.Join(f.root, "workspaces", f.name)
					a.afterProvision = func() {
						if drift != "claim" {
							replaceSession(t, path, drift == "inode")
						} else {
							a.claims["trees"].Metadata.UID = "replaced"
						}
					}
					before, n := f.journal(t)
					_, err = f.c.Launch(ctx, f.call)
					expectCompatibilityHold(t, err)
					p := a.pod
					if p == nil || p.Metadata.UID == original.Launch.PodUID || (p.Metadata.Name != f.name) != warm {
						t.Fatal("missing candidate")
					}
					f.restart(t)
					c := f.c
					probe := &recoveryClient{relaunchAPI: a}
					c.client = probe
					if op == "failed-status" || op == "failed-put" || op == "failure-sweep" {
						p.Status.Phase = "Failed"
					}
					if op == "finalizer" {
						now := time.Now()
						p.Metadata.DeletionTimestamp = &now
						stoppedContainers(t, p)
					}
					if _, err := f.h.parking.Lookup(ctx, f.call.Principal, f.name, ""); err == nil {
						t.Fatal("reported unbound successor through parking")
					}
					requests, assignments, deletes, body := a.creates, a.claimsMade, a.deletes, wireJSON(p)
					switch op {
					case "status", "failed-status":
						_, err = c.Status(ctx, f.call)
					case "failed-put":
						_, err = c.Launch(ctx, f.call)
					case "stop":
						_, err = c.Stop(ctx, f.call)
					case "failure-sweep", "idle-sweep":
						c.activity[f.name] = activityEntry{last: time.Now().Add(-24 * time.Hour)}
						if op == "failure-sweep" {
							c.disableIdleEviction = true
						}
						if e := c.sweep(ctx); e != nil {
							t.Fatal(e)
						}
					case "finalizer":
						if e := c.writers.retireCandidate(ctx, p); e != nil {
							t.Fatal(e)
						}
					case "exec", "forward":
						call := f.call
						call.PodPort = "8080"
						req := httptest.NewRequest("POST", "/", nil)
						req.Header.Set("X-Paseo-Sandbox-Profile", call.Pool)
						req.Header.Set("X-Paseo-Sandbox-Privileged", "false")
						admit := func() { t.Fatal("admitted stream") }
						if op == "exec" {
							err = c.Exec(httptest.NewRecorder(), req, call, admit)
						} else {
							err = c.PortForward(httptest.NewRecorder(), req, call, admit)
						}
					case "work":
						j := &jobFixture{parkingAPI: f.api, t: t, parent: leadership.PodIdentity{Name: p.Metadata.Name, UID: p.Metadata.UID}, ambiguous: true}
						if json.Unmarshal([]byte(sampleAPI), &j.cfg) != nil || j.cfg.validate(c.pools) != nil {
							t.Fatal("workload fixture")
						}
						c.jobs = j
						if code := sendWork(&workloadAPI{c, &j.cfg}, "PUT"); code != 409 || j.creates != 0 {
							t.Errorf("temporary admission %d, creates %d", code, j.creates)
						}
					case "recovery":
						holdRelaunch(t, f, a)
					}
					bound, e := c.store.BoundPod(f.name)
					after, m := f.journal(t)
					if e != nil || bound != "" || a.pod != p || !bytes.Equal(body, wireJSON(a.pod)) || n != m || !bytes.Equal(before, after) || a.deletes != deletes || a.creates != requests || a.claimsMade != assignments || probe.forwards != 0 || c.crashes.last(f.name) != nil {
						t.Fatal("mutated rejected successor", op, a.deletes, probe.forwards, e)
					}
					if op != "recovery" {
						if op == "status" || op == "failed-status" || op == "failed-put" || op == "stop" || op == "exec" || op == "forward" {
							expectCompatibilityHold(t, err)
						}
						return
					}
					if drift != "claim" {
						if drift == "replaced" {
							if err := os.Rename(path, path+"-different"); err != nil {
								t.Fatal(err)
							}
						}
						if err := os.Rename(path+"-saved", path); err != nil {
							t.Fatal(err)
						}
					} else {
						a.claims["trees"].Metadata.UID = "uid-trees"
					}
					// Matching claims alone do not prove this writer has been bound.
					_, err = c.Status(ctx, f.call)
					expectCompatibilityHold(t, err)
					f.launch(t)
					f.launch(t)
					current, seq, e := c.parkingRecord(f.name)
					if e != nil || seq != n+1 || current.Launch.Session != original.Launch.Session || current.Launch.PodUID != p.Metadata.UID || a.pod != p || a.creates != requests || a.claimsMade != assignments || !f.status(t, "").CanPark {
						t.Fatal("did not recover exactly once", e)
					}
					if _, err = c.Status(ctx, f.call); err != nil {
						t.Fatal(err)
					}
					stopWriter(t, f)
				})
			}
		}
	}
}

func TestParkRecoverySelection(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, cut := range []string{"active", "renamed", "unbound"} {
			for _, change := range []string{"missing", "different", "claim"} {
				t.Run(fmt.Sprintf("warm-%t/%s/%s", warm, cut, change), func(t *testing.T) {
					f, a, s := mountFixture(t, true)
					empty := s.record
					requireEdit(t, f, 1, true)
					other := s.record
					requireEdit(t, f, 1, false)
					requireEdit(t, f, 0, true)
					matching := s.record
					if warm {
						standby(t, f)
					}
					f.launch(t)
					p := a.pod
					if f.apply(t, "park", "pause", f.status(t, "")).State != "parking" {
						t.Fatal("park")
					}
					stoppedContainers(t, p)
					source := filepath.Join(f.root, "slots", p.Metadata.Name, f.name)
					dest := filepath.Join(f.root, "workspaces", f.name)
					marker, err := os.Lstat(source)
					if err != nil {
						t.Fatal(err)
					}
					if cut != "active" {
						if err := os.Rename(source, dest); err != nil {
							t.Fatal(err)
						}
						source = dest
					}
					if cut == "unbound" {
						if err := os.Remove(filepath.Join(f.root, "bindings", f.name)); err != nil {
							t.Fatal(err)
						}
					}
					s.record = empty
					switch change {
					case "different":
						s.record = other
					case "claim":
						s.record = matching
						a.claims["books"].Metadata.UID = "other"
					}
					f.restart(t)
					s.connect(t, f)
					before, n := f.journal(t)
					bound, err := f.c.store.BoundPod(f.name)
					if err != nil {
						t.Fatal(err)
					}
					if err := f.c.writers.retireCandidate(t.Context(), p); err != nil {
						t.Fatal(err)
					}
					got, err := os.Lstat(source)
					now, e := f.c.store.BoundPod(f.name)
					after, m := f.journal(t)
					if err != nil || !os.SameFile(marker, got) || e != nil || now != bound || a.pod != p || a.deletes != 1 || n != m || !bytes.Equal(before, after) {
						t.Fatal("advanced Park across selection drift", err, e)
					}
					s.record = matching
					a.claims["books"].Metadata.UID = "uid-books"
					f.restart(t)
					s.connect(t, f)
					if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || a.pod != nil || a.deletes != 1 {
						t.Fatal("matching cleanup failed", err)
					}
					parked := f.status(t, "")
					if !parked.CanRequeue || f.apply(t, "requeue", "resume", parked).State != "restoring" {
						t.Fatal("resume")
					}
					got, err = os.Lstat(filepath.Join(f.root, "slots", f.name, f.name))
					if err != nil || !os.SameFile(marker, got) || !f.status(t, "").CanPark {
						t.Fatal("lost original session", err)
					}
				})
			}
		}
	}
}

func TestFirstBindingInterruption(t *testing.T) {
	for _, path := range []string{"cold", "warm", "handoff"} {
		t.Run(path, func(t *testing.T) {
			f, a := relaunchFixture(t, parkingPool)
			q := a.claims["trees"]
			q.Status.Phase, q.Spec.VolumeName = "Pending", ""
			f.launch(t)
			old, n, err := f.c.parkingRecord(f.name)
			if err != nil || old.Launch.Claims["trees"].Volume != "" {
				t.Fatal("initial pin", err)
			}
			if path == "handoff" {
				p := a.pod
				if _, err := f.c.Stop(t.Context(), f.call); err != nil {
					t.Fatal(err)
				}
				if err := f.c.store.SaveHandoff(replacementItem{Workspace: f.name, PodUID: p.Metadata.UID, PodName: p.Metadata.Name, Principal: f.call.Principal, Reason: "ProfileChanged", Identity: podIdentity(p)}); err != nil {
					t.Fatal(err)
				}
				q.Status.Phase, q.Spec.VolumeName = "Bound", "first"
				if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || a.pod != p {
					t.Fatal("retired before termination", err)
				}
				if _, m := f.journal(t); m != n {
					t.Fatal("premature pin")
				}
				finishStop(t, f, p)
				q.Spec.VolumeName = "second"
			} else {
				stopWriter(t, f)
				q.Status.Phase, q.Spec.VolumeName = "Bound", "first"
				if path == "warm" {
					standby(t, f)
				}
				a.afterProvision = func() { q.Spec.VolumeName = "second" }
				_, err = f.c.Launch(t.Context(), f.call)
				expectCompatibilityHold(t, err)
			}
			f.restart(t)
			// Model an inconsistent observation for the same claim UID. This is
			// independent of whether a cluster allows changing a bound PVC.
			before, seq := f.journal(t)
			if path == "handoff" {
				saved, e := f.c.store.LoadHandoff()
				if e != nil || len(saved) == 0 {
					t.Fatal("lost handoff", e)
				}
				if err := f.c.drainReplacements(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got, e := f.c.store.LoadHandoff(); e != nil || !bytes.Equal(got, saved) {
					t.Fatal("settled with a different first volume", e)
				}
			} else {
				holdRelaunch(t, f, a)
			}
			if raw, m := f.journal(t); seq != n+1 || seq != m || !bytes.Equal(raw, before) {
				t.Fatal("did not preserve first binding")
			}
			pin := old.Launch.Claims["trees"]
			pin.Volume = "first"
			old.Launch.Claims["trees"] = pin
			if !bytes.Equal(before, wireJSON(old)) {
				t.Fatal("changed fields outside first binding")
			}
			q.Spec.VolumeName = "first"
			if path == "handoff" {
				if err := f.c.drainReplacements(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got, e := f.c.store.LoadHandoff(); e != nil || len(got) != 0 {
					t.Fatal("matching handoff held", e)
				}
			}
			f.launch(t)
			current, _, e := f.c.parkingRecord(f.name)
			if e != nil || current.Launch.Claims["trees"] != pin || current.Launch.Session != old.Launch.Session || a.creates != 2 || a.claimsMade > 1 || !f.status(t, "").CanPark {
				t.Fatal("matching recovery failed", e)
			}
		})
	}
}

func TestTargetlessSuccessorRestart(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm-%t", warm), func(t *testing.T) {
			f, a := relaunchFixture(t, parkingPool)
			f.launch(t)
			stopWriter(t, f)
			if warm {
				standby(t, f)
			}
			before, n := f.journal(t)
			f.call.parkingTarget = false
			f.launch(t)
			p := a.pod
			f.restart(t)
			f.launch(t)
			if b, err := f.c.store.BoundPod(f.name); err != nil || b != p.Metadata.Name || f.status(t, "").CanPark {
				t.Fatal("targetless binding", err)
			}
			if raw, m := f.journal(t); m != n || !bytes.Equal(raw, before) {
				t.Fatal("targetless PUT replaced launch evidence")
			}
			f.call.parkingTarget = true
			f.launch(t)
			f.restart(t)
			f.launch(t)
			r, m, err := f.c.parkingRecord(f.name)
			if err != nil || m != n+1 || r.Launch.PodUID != p.Metadata.UID || p != a.pod || a.creates != 2 || (a.claimsMade == 1) != warm || !f.status(t, "").CanPark {
				t.Fatal("verified PUT did not reuse targetless launch", err)
			}
			stopWriter(t, f)
		})
	}
}

func TestFirstBindingHistory(t *testing.T) {
	f, a, s := mountFixture(t, true)
	f.launch(t)
	f.park(t)
	if f.apply(t, "requeue", "first", f.status(t, "")).State != "restoring" {
		t.Fatal("resume")
	}
	stopWriter(t, f)
	requireEdit(t, f, 0, true)
	q := a.claims["books"]
	q.Status.Phase, q.Spec.VolumeName = "Pending", ""
	f.launch(t)
	r, n, err := f.c.parkingRecord(f.name)
	if err != nil || len(r.Ready) != 1 || r.Prior != 2 || len(r.History) != 2 || r.Launch.Claims["books"] != (claimPin{UID: "uid-books"}) {
		t.Fatal("missing history", err)
	}
	// A temporary Job intent whose create response was lost must survive.
	r.Jobs = []jobPin{{Pod: f.name, ParentUID: a.pod.Metadata.UID, Label: "example", Name: "task"}}
	if err := f.c.record(t.Context(), f.name, n, r); err != nil {
		t.Fatal(err)
	}
	stopWriter(t, f)
	q.Status.Phase, q.Spec.VolumeName = "Bound", "first"
	a.afterProvision = func() { q.Spec.VolumeName = "other" }
	_, err = f.c.Launch(t.Context(), f.call)
	expectCompatibilityHold(t, err)
	f.restart(t)
	s.connect(t, f)
	holdRelaunch(t, f, a)
	r.Launch.Claims["books"] = claimPin{UID: "uid-books", Volume: "first"}
	if raw, m := f.journal(t); m != n+2 || !bytes.Equal(raw, wireJSON(r)) {
		t.Fatal("first binding rewrote history or dropped Job")
	}
	q.Spec.VolumeName = "first"
	f.launch(t)
	got, m, err := f.c.parkingRecord(f.name)
	if err != nil || m != n+3 || !bytes.Equal(wireJSON(got.Jobs), wireJSON(r.Jobs)) || !bytes.Equal(wireJSON(got.Ready), wireJSON(r.Ready)) ||
		!bytes.Equal(wireJSON(got.History), wireJSON(r.History)) || got.Prior != r.Prior || f.status(t, "").CanPark {
		t.Fatal("recovery lost evidence", err)
	}
}

// Simulate a competing append after Launch reads the old sequence, before
// the controller can commit the first binding. Only the injected append wins.
type bindingConflict struct {
	*relaunchAPI
	appendOnce func()
}

func (a *bindingConflict) GetVolumeClaim(ctx context.Context, name string) (*leadership.VolumeClaim, error) {
	if a.appendOnce != nil {
		appendOnce := a.appendOnce
		a.appendOnce = nil
		appendOnce()
	}
	return a.relaunchAPI.GetVolumeClaim(ctx, name)
}

func TestFirstBindingConflict(t *testing.T) {
	for _, path := range []string{"cold", "warm", "handoff"} {
		t.Run(path, func(t *testing.T) {
			f, a := relaunchFixture(t, parkingPool)
			q := a.claims["trees"]
			q.Status.Phase, q.Spec.VolumeName = "Pending", ""
			f.launch(t)
			if path == "handoff" {
				p := a.pod
				if _, err := f.c.Stop(t.Context(), f.call); err != nil {
					t.Fatal(err)
				}
				if err := f.c.store.SaveHandoff(replacementItem{Workspace: f.name, PodUID: p.Metadata.UID, PodName: p.Metadata.Name, Principal: f.call.Principal, Reason: "ProfileChanged", Identity: podIdentity(p)}); err != nil {
					t.Fatal(err)
				}
				stoppedContainers(t, p)
			} else {
				stopWriter(t, f)
				if path == "warm" {
					standby(t, f)
				}
			}
			before, n := f.journal(t)
			bound, err := f.c.store.BoundPod(f.name)
			if err != nil {
				t.Fatal(err)
			}
			creates, body := a.creates, wireJSON(a.pod)
			q.Status.Phase, q.Spec.VolumeName = "Bound", "first"
			f.c.client = &bindingConflict{a, func() {
				if err := f.c.store.AppendParking(f.name, n, before); err != nil {
					t.Fatal(err)
				}
			}}
			if path == "handoff" {
				if err := f.c.writers.retireCandidate(t.Context(), a.pod); err != nil {
					t.Fatal(err)
				}
				if saved, err := f.c.store.LoadHandoff(); err != nil || len(saved) == 0 {
					t.Fatal("lost handoff", err)
				}
			} else if _, err := f.c.Launch(t.Context(), f.call); err == nil {
				t.Fatal("conflicting write succeeded")
			}
			after, m := f.journal(t)
			if now, err := f.c.store.BoundPod(f.name); err != nil || now != bound || !bytes.Equal(before, after) || m != n+1 || a.creates != creates || a.claimsMade != 0 || !bytes.Equal(body, wireJSON(a.pod)) {
				t.Fatal("mutation after conflicting write", err)
			}
			f.c.client = a
			if path == "handoff" {
				finishStop(t, f, a.pod)
				if err := f.c.drainReplacements(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			f.launch(t)
			if !f.status(t, "").CanPark {
				t.Fatal("matching retry failed")
			}
		})
	}
}

type retirementProbe func() int

func (probe retirementProbe) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: probe(), Body: http.NoBody}, nil
}

func TestFirstBindingFence(t *testing.T) {
	f, a := relaunchFixture(t, parkingPool)
	q := a.claims["trees"]
	q.Status.Phase, q.Spec.VolumeName = "Pending", ""
	f.launch(t)
	p := a.pod
	p.Status.Phase = "Failed"
	if _, err := f.c.Stop(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	if err := f.c.store.SaveHandoff(replacementItem{Workspace: f.name, PodUID: p.Metadata.UID, PodName: p.Metadata.Name, Principal: f.call.Principal, Reason: "ProfileChanged", Identity: podIdentity(p)}); err != nil {
		t.Fatal(err)
	}
	q.Status.Phase, q.Spec.VolumeName = "Bound", "first"
	before, n := f.journal(t)
	attempts := 0
	probe := retirementProbe(func() int {
		attempts++
		switch attempts {
		case 1:
			return http.StatusConflict
		case 2:
			q.Spec.VolumeName = "other"
		}
		return http.StatusNoContent
	})
	f.c.writers.fence = &writerFence{endpoint: "https://fixture.invalid/", client: http.Client{Transport: probe}}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := f.c.writers.retireCandidate(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		raw, m := f.journal(t)
		if bound, err := f.c.store.BoundPod(f.name); err != nil || bound != p.Metadata.Name || attempts != attempt || a.pod != p || n != m || !bytes.Equal(before, raw) {
			t.Fatal("advanced without stable termination and storage proof", err)
		}
	}
	q.Spec.VolumeName = "first"
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	r, m, err := f.c.parkingRecord(f.name)
	if err != nil || a.pod != nil || attempts != 3 || m != n+1 || r.Launch.Claims["trees"].Volume != "first" {
		t.Fatal("matching fence recovery", err)
	}
}

// Simulate an interrupted older provision. A UID-only stamp cannot say
// whether today's volume is the one used before creation.
func TestFirstBindingMissingBeforeRecovery(t *testing.T) {
	f, a := relaunchFixture(t, parkingPool)
	q := a.claims["trees"]
	q.Status.Phase, q.Spec.VolumeName = "Pending", ""
	f.launch(t)
	stopWriter(t, f)
	q.Status.Phase, q.Spec.VolumeName = "Bound", "first"
	m, err := f.c.pools[f.call.Pool].build(f.name, f.call.Principal, f.call.Body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.createWithSlot(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	q.Spec.VolumeName = "second"
	holdRelaunch(t, f, a)
	q.Spec.VolumeName = "first"
	holdRelaunch(t, f, a)
}
