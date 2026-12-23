package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

// Use the same assignment, API objects and persisted session across retirement.
type relaunchAPI struct {
	*reservationAPI
	claimsMade     int
	denied         string
	afterProvision func()
	beforeList     func()
}

func (a *relaunchAPI) GetVolumeClaim(ctx context.Context, name string) (*leadership.VolumeClaim, error) {
	if a.denied == name {
		return nil, errors.New("claim unavailable")
	}
	return a.parkingAPI.GetVolumeClaim(ctx, name)
}

func (a *relaunchAPI) ListWorkspacePods(ctx context.Context, selector string) ([]leadership.WorkspacePod, error) {
	if a.beforeList != nil && strings.Contains(selector, poolLabel+"=") {
		a.beforeList()
		a.beforeList = nil
	}
	return a.reservationAPI.ListWorkspacePods(ctx, selector)
}

func (a *relaunchAPI) CreateWorkspace(ctx context.Context, value any) (*leadership.WorkspacePod, error) {
	p, err := a.parkingAPI.CreateWorkspace(ctx, value)
	if err == nil && a.afterProvision != nil {
		a.afterProvision()
	}
	return p, err
}

func (a *relaunchAPI) ClaimWorkspace(ctx context.Context, p *leadership.WorkspacePod, l, annotations map[string]string) (*leadership.WorkspacePod, error) {
	a.claimsMade++
	pod, err := a.reservationAPI.ClaimWorkspace(ctx, p, l, annotations)
	if err == nil && a.afterProvision != nil {
		a.afterProvision()
	}
	return pod, err
}

func relaunchFixture(t *testing.T, pool string) (*manualFixture, *relaunchAPI) {
	t.Helper()
	f := newManual(t, pool)
	a := &relaunchAPI{reservationAPI: &reservationAPI{parkingAPI: f.api}}
	f.c.client, f.c.writers.client, f.c.warm.client = a, a, a
	return f, a
}

func standby(t *testing.T, f *manualFixture) {
	t.Helper()
	c := f.c
	c.warm.inventory = map[string]*warmInventory{}
	c.warm.create, c.warm.report = c.createWithSlot, c.reportPod
	entry := map[string]any{"id": strings.Repeat("c", 32), "root": "/workspace/demo", "claimed": false}
	q := Request{Principal: "worker", Pool: "tools", Body: map[string]json.RawMessage{
		"credentialRevision": wireJSON(strings.Repeat("a", 64)), "reservations": wireJSON([]any{entry}),
	}}
	if _, err := c.PublishPool(t.Context(), q); err != nil || f.api.pod == nil || slotWorkspace(f.api.pod) != "" {
		t.Fatal("standby", err)
	}
}

func stopWriter(t *testing.T, f *manualFixture) {
	t.Helper()
	p := f.api.pod
	if _, err := f.c.Stop(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	finishStop(t, f, p)
}

func finishStop(t *testing.T, f *manualFixture, p *leadership.WorkspacePod) {
	t.Helper()
	stoppedContainers(t, p)
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || f.api.pod != nil {
		t.Fatal("retire", err)
	}
}

func replaceSession(t *testing.T, path string, missing bool) {
	t.Helper()
	if err := os.Rename(path, path+"-saved"); err != nil {
		t.Fatal(err)
	}
	if !missing {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func holdRelaunch(t *testing.T, f *manualFixture, a *relaunchAPI) {
	t.Helper()
	before, n := f.journal(t)
	creates, claims, body := a.creates, a.claimsMade, wireJSON(a.pod)
	_, err := f.c.Launch(t.Context(), f.call)
	expectCompatibilityHold(t, err)
	b, err := f.c.store.BoundPod(f.name)
	after, m := f.journal(t)
	if err != nil || b != "" || creates != a.creates || claims != a.claimsMade || !bytes.Equal(body, wireJSON(a.pod)) || m != n || !bytes.Equal(before, after) {
		t.Fatal("writer, assignment, binding or journal changed", err)
	}
}

func TestRetainedRelaunch(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, change := range []string{"missing", "replaced", "uid", "volume", "denied", "absent", "unbound", "matching", "first-binding"} {
			t.Run(fmt.Sprintf("warm-%t/%s", warm, change), func(t *testing.T) {
				f, a := relaunchFixture(t, parkingPool)
				q := a.claims["trees"]
				if change == "first-binding" {
					q.Status.Phase, q.Spec.VolumeName = "Pending", ""
				}
				f.launch(t)
				old, _, err := f.c.parkingRecord(f.name)
				if err != nil || !old.Launch.pinned() {
					t.Fatal(err)
				}
				stopWriter(t, f)
				f.restart(t)
				if warm {
					standby(t, f)
				}
				path := filepath.Join(f.root, "workspaces", f.name)
				switch change {
				case "missing", "replaced":
					replaceSession(t, path, change == "missing")
				case "uid":
					q.Metadata.UID = "reused"
				case "volume":
					q.Spec.VolumeName = "moved"
				case "denied":
					a.denied = "trees"
				case "absent":
					delete(a.claims, "trees")
				case "unbound":
					q.Status.Phase, q.Spec.VolumeName = "Pending", ""
				case "matching", "first-binding":
					q.Status.Phase, q.Spec.VolumeName = "Bound", "volume-trees"
					f.launch(t)
					now, _, err := f.c.parkingRecord(f.name)
					if err != nil || now.Launch.Session != old.Launch.Session || now.Launch.PodUID == old.Launch.PodUID || now.Launch.Claims["trees"].Volume != "volume-trees" || (now.Launch.Warm != nil) != warm || !f.status(t, "").CanPark {
						t.Fatal("valid successor held", err)
					}
					return
				}
				holdRelaunch(t, f, a)
				if _, err := os.Lstat(filepath.Join(f.root, "slots", f.name)); !os.IsNotExist(err) {
					t.Fatal("created cold slot")
				}
				if change == "missing" {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatal("reinitialized missing session")
					}
				}
				if change == "replaced" {
					if files, err := os.ReadDir(path); err != nil || len(files) != 0 {
						t.Fatal("initialized wrong directory")
					}
				}
			})
		}
	}
}

func TestHandoffRetainedPins(t *testing.T) {
	for _, change := range []string{"uid", "volume", "denied", "first-binding", "matching"} {
		t.Run(change, func(t *testing.T) {
			f, a := relaunchFixture(t, parkingPool)
			q := a.claims["trees"]
			if change == "first-binding" {
				q.Status.Phase, q.Spec.VolumeName = "Pending", ""
			}
			f.launch(t)
			p := a.pod
			item := replacementItem{Workspace: f.name, PodUID: p.Metadata.UID, PodName: p.Metadata.Name, Principal: f.call.Principal, Reason: "ProfileChanged", Identity: podIdentity(p)}
			stopWriter(t, f)
			if err := f.c.store.SaveHandoff(item); err != nil {
				t.Fatal(err)
			}
			f.restart(t)
			switch change {
			case "uid":
				q.Metadata.UID = "replacement"
			case "volume":
				q.Spec.VolumeName = "replacement"
			case "denied":
				a.denied = "trees"
			case "first-binding":
				q.Status.Phase, q.Spec.VolumeName = "Bound", "first"
			}
			saved, err := f.c.store.LoadHandoff()
			if err != nil || len(saved) == 0 {
				t.Fatal(err)
			}
			before, n := f.journal(t)
			if err := f.c.drainReplacements(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, err := f.c.store.LoadHandoff()
			if err != nil {
				t.Fatal(err)
			}
			if change == "matching" || change == "first-binding" {
				if len(got) != 0 {
					t.Fatal("proved handoff held")
				}
				if change == "first-binding" {
					q.Spec.VolumeName = "second"
					holdRelaunch(t, f, a)
				}
				return
			}
			if !bytes.Equal(got, saved) {
				t.Fatal("lost unverified handoff")
			}
			holdRelaunch(t, f, a)
			if after, m := f.journal(t); m != n || !bytes.Equal(before, after) {
				t.Fatal("changed launch receipt")
			}
		})
	}
}

func TestRetainedBindingRetry(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, change := range []string{"missing", "other-inode", "claim", "volume", "late-list"} {
			if !warm && change == "late-list" {
				continue
			}
			t.Run(fmt.Sprintf("warm-%t/%s", warm, change), func(t *testing.T) {
				f, a := relaunchFixture(t, parkingPool)
				f.launch(t)
				stopWriter(t, f)
				if warm {
					standby(t, f)
				}
				before, n := f.journal(t)
				path := filepath.Join(f.root, "workspaces", f.name)
				a.afterProvision = func() {
					switch change {
					case "missing", "other-inode":
						replaceSession(t, path, change == "missing")
					case "claim":
						a.claims["trees"].Metadata.UID = "replacement"
					case "volume":
						a.claims["trees"].Spec.VolumeName = "moved"
					}
				}
				if change == "late-list" {
					a.beforeList = func() { replaceSession(t, path, true) }
					holdRelaunch(t, f, a)
					return
				}
				_, err := f.c.Launch(t.Context(), f.call)
				expectCompatibilityHold(t, err)
				if got, err := f.c.store.BoundPod(f.name); err != nil || got != "" || a.pod == nil {
					t.Fatal("bound despite drift", err)
				}
				f.restart(t)
				holdRelaunch(t, f, a)
				if after, m := f.journal(t); m != n || !bytes.Equal(before, after) {
					t.Fatal("changed retained proof")
				}
				switch change {
				case "other-inode":
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					fallthrough
				case "missing":
					if err := os.Rename(path+"-saved", path); err != nil {
						t.Fatal(err)
					}
				case "claim":
					a.claims["trees"].Metadata.UID = "uid-trees"
				case "volume":
					a.claims["trees"].Spec.VolumeName = "volume-trees"
				}
				f.launch(t)
				if !f.status(t, "").CanPark || a.creates != 2 || a.claimsMade > 1 {
					t.Fatal("failed to reuse exact writer")
				}
			})
		}
	}
}

func TestHandoffBeforeRetirement(t *testing.T) {
	f, a := relaunchFixture(t, parkingPool)
	f.launch(t)
	p := a.pod
	if _, err := f.c.Stop(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	stoppedContainers(t, p)
	if err := f.c.store.SaveHandoff(replacementItem{Workspace: f.name, PodUID: p.Metadata.UID, PodName: p.Metadata.Name, Principal: f.call.Principal, Reason: "ProfileChanged", Identity: podIdentity(p)}); err != nil {
		t.Fatal(err)
	}
	before, n := f.journal(t)
	handoff, err := f.c.store.LoadHandoff()
	if err != nil {
		t.Fatal(err)
	}
	a.denied = "trees"
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || a.pod != p {
		t.Fatal("retired with unknown claims", err)
	}
	if got, err := f.c.store.LoadHandoff(); err != nil || !bytes.Equal(handoff, got) {
		t.Fatal("lost handoff", err)
	}
	if after, m := f.journal(t); m != n || !bytes.Equal(before, after) {
		t.Fatal("rewrote receipt")
	}
	if b, err := f.c.store.BoundPod(f.name); err != nil || b != p.Metadata.Name {
		t.Fatal("released binding", err)
	}
	a.denied = ""
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || a.pod != nil {
		t.Fatal("matching retirement failed", err)
	}
}

func TestRelaunchRequiresTargetForProof(t *testing.T) {
	f, _ := relaunchFixture(t, parkingPool)
	f.launch(t)
	stopWriter(t, f)
	before, n := f.journal(t)
	f.call.parkingTarget = false
	f.launch(t)
	if after, m := f.journal(t); m != n || !bytes.Equal(before, after) || f.status(t, "").CanPark {
		t.Fatal("unverified target wrote new proof")
	}
	f.call.parkingTarget = true
	f.launch(t)
	if _, m := f.journal(t); m != n+1 || !f.status(t, "").CanPark || f.api.creates != 2 {
		t.Fatal("verified retry did not reuse writer")
	}
}
