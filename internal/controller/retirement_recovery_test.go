package controller

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
)

func TestParkRetirementBoundaries(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, cut := range []string{"before-rename", "renamed", "unbound", "slot-removed", "changed-binding", "competing-source", "other-inode", "wrong-writer", "not-stopped", "lost-leader"} {
			t.Run(fmt.Sprintf("warm-%t/%s", warm, cut), func(t *testing.T) {
				var f *manualFixture
				if warm {
					f, _ = warmFixture(t, true)
				} else {
					f = newManual(t, parkingPool)
					f.launch(t)
				}
				p := f.api.pod
				physical := p.Metadata.Name
				inode, err := f.c.store.SessionInode(f.name, physical)
				if err != nil || f.apply(t, "park", "pause", f.status(t, "")).State != "parking" {
					t.Fatal("park", err)
				}
				if cut != "not-stopped" {
					stoppedContainers(t, p)
				}
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				slot := filepath.Join(f.root, "slots", physical)
				source := filepath.Join(slot, f.name)
				target := filepath.Join(f.root, "workspaces", f.name)
				binding := filepath.Join(f.root, "bindings", f.name)
				if cut != "before-rename" {
					must(os.Rename(source, target))
				}
				switch cut {
				case "unbound", "slot-removed":
					must(os.Remove(binding))
					if cut == "slot-removed" {
						must(os.Remove(slot))
					}
				case "other-inode":
					must(os.Rename(target, target+"-aside"))
					must(os.Mkdir(target, 0700))
				case "competing-source":
					must(os.Mkdir(source, 0700))
				case "changed-binding":
					must(os.Remove(binding))
					must(os.Symlink("workspace-"+strings.Repeat("a", 32), binding))
				case "wrong-writer":
					p.Metadata.UID = "different"
				}
				f.restart(t)
				if cut == "lost-leader" {
					f.c.leader.(*parkingLeader).accept = false
				}
				before, n := f.journal(t)
				bound, err := f.c.store.BoundPod(f.name)
				must(err)
				must(f.c.writers.retireCandidate(t.Context(), p))
				if after, m := f.journal(t); n != m || !bytes.Equal(before, after) || f.api.deletes != 1 || f.api.creates != 1 {
					t.Fatal("retirement replayed a mutation")
				}
				switch cut {
				case "before-rename", "renamed", "unbound", "slot-removed":
					if f.api.pod != nil {
						t.Fatal("writer stranded")
					}
					f.restart(t)
					must(f.c.writers.retireCandidate(t.Context(), p))
					if got, err := f.c.store.SessionInode(f.name, ""); err != nil || got != inode || !f.status(t, "").CanRequeue {
						t.Fatal("wrong session after cleanup", err)
					}
					if f.apply(t, "requeue", "resume", f.status(t, "")).State != "restoring" {
						t.Fatal("unable to resume after recovery")
					}
					if got, err := f.c.store.SessionInode(f.name, f.name); err != nil || got != inode {
						t.Fatal("replaced session", err)
					}
				default:
					if got, err := f.c.store.BoundPod(f.name); err != nil || got != bound || f.api.pod != p {
						t.Fatal("unsafe retirement", err)
					}
					if _, err := os.Lstat(target); err != nil {
						t.Fatal("destination removed", err)
					}
				}
			})
		}
	}
}

type lostRestoreLeader struct {
	*parkingAPI
	leader *parkingLeader
}

func (a lostRestoreLeader) CreateWorkspace(ctx context.Context, obj any) (*leadership.WorkspacePod, error) {
	p, err := a.parkingAPI.CreateWorkspace(ctx, obj)
	a.leader.accept = false
	return p, err
}

func TestRestoreCreationLosesLeadership(t *testing.T) {
	f := newManual(t, parkingPool)
	f.launch(t)
	f.park(t)
	before := f.status(t, "")
	f.c.client = lostRestoreLeader{f.api, f.c.leader.(*parkingLeader)}
	if got := f.apply(t, "requeue", "resume", before); got.State != "unknown" {
		t.Fatal(got)
	}
	f.restart(t)
	p := f.api.pod
	r, n, err := f.c.parkingRecord(f.name)
	if err != nil || p == nil || r.State != "restoring" || len(r.Ready) != 0 || r.Launch.PodUID == p.Metadata.UID {
		t.Fatal("new leader inferred acceptance or readiness", err)
	}
	if got := f.status(t, "resume"); got.State != "restoring" || got.CanPark || got.CanRequeue {
		t.Fatal(got)
	}
	for _, op := range []string{"resume", "other"} {
		if got := f.apply(t, "requeue", op, before); got.State == "running" || got.State == "restoring" {
			t.Fatal("replayed restore", got)
		}
	}
	if _, err := f.c.Launch(t.Context(), f.call); err == nil {
		t.Fatal("launched over ambiguous writer")
	}
	if _, m := f.journal(t); n != m || f.api.creates != 2 || f.api.deletes != 1 || f.api.pod != p {
		t.Fatal("writer changed")
	}
	if got, err := f.c.store.SessionInode(f.name, ""); err != nil || got != r.Launch.Session {
		t.Fatal("session bound after leadership loss", err)
	}
}

func TestRetiredJobsAfterTwoStops(t *testing.T) {
	for _, scenario := range []string{"confirmed", "lost", "late-worker"} {
		t.Run(scenario, func(t *testing.T) {
			lost := scenario == "lost"
			f, j, a := newJobs(t)
			j.ambiguous = lost
			if (sendWork(a, "PUT") == 201) == lost {
				t.Fatal("unexpected job result")
			}
			j.job = nil
			if scenario != "late-worker" {
				j.worker = nil
			}
			stop := func() {
				t.Helper()
				p := f.api.pod
				if _, err := f.c.Stop(t.Context(), f.call); err != nil {
					t.Fatal(err)
				}
				stoppedContainers(t, p)
				if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || f.api.pod != nil {
					t.Fatal("retirement", err)
				}
			}
			stop()
			f.launch(t)
			stop()
			f.restart(t)
			f.c.jobs, f.c.client = j, j
			before, n := f.journal(t)
			q := parking.Request{WorkspaceID: f.call.Workspace}
			if scenario == "late-worker" {
				if got := f.h.parkingResult(t.Context(), "worker", "tools", "status", q, true); got != q.Held("authority_unavailable") {
					t.Fatal("late worker ignored", got)
				}
				j.worker = nil
			}
			reason := "no_active_instance"
			if lost {
				reason = "authority_unavailable"
			}
			if got := f.h.parkingResult(t.Context(), "worker", "tools", "status", q, true); got != q.Held(reason) {
				t.Fatal(got)
			}
			if after, m := f.journal(t); n != m || !bytes.Equal(before, after) {
				t.Fatal("passive reconciliation mutated journal")
			}
		})
	}
}
