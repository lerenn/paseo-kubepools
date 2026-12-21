package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
)

// Ordinary Stop and idle expiry use UID preconditions without an RV.
type ordinaryJobs struct{ *jobFixture }

func (j ordinaryJobs) DeleteSandbox(ctx context.Context, p *leadership.SandboxPod, rv bool) error {
	return j.parkingAPI.DeleteSandbox(ctx, p, true)
}

func stoppedContainers(t *testing.T, p *leadership.SandboxPod) {
	t.Helper()
	for _, container := range p.Spec.Containers {
		var cs leadership.ContainerStatus
		if err := json.Unmarshal([]byte(`{"state":{"terminated":{"containerID":"finished"}}}`), &cs); err != nil {
			t.Fatal(err)
		}
		cs.Name = container.Name
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, cs)
	}
}

func TestTemporaryPriorOwner(t *testing.T) {
	for _, tc := range []string{"stop", "idle", "surviving-worker", "replacement", "lost", "new-job", "history"} {
		t.Run(tc, func(t *testing.T) {
			f, j, a := newJobs(t)
			if tc == "history" {
				f.park(t)
				if f.apply(t, "requeue", "first-return", f.status(t, "")).State != "restoring" {
					t.Fatal("no initial return")
				}
				j.parent.UID = f.api.pod.Metadata.UID
			}
			j.ambiguous = tc == "lost"
			code := sendWork(a, "PUT")
			if j.ambiguous {
				if code == 201 {
					t.Fatal("unconfirmed accepted")
				}
			} else if code != 201 {
				t.Fatal(code)
			}
			prior := j.job
			if !j.ambiguous && sendWork(a, "DELETE") != 204 {
				t.Fatal("job removal")
			}
			j.job = nil
			if tc == "replacement" {
				prior.Metadata.UID = "foreign"
				j.job = prior
			}
			if tc != "surviving-worker" {
				j.worker = nil
			}
			f.c.client = ordinaryJobs{j}
			old := f.api.pod
			if tc == "idle" {
				f.c.activity[f.name] = activityEntry{last: time.Now().Add(-24 * time.Hour)}
				release, err := f.c.locks.acquire(t.Context(), f.name)
				if err != nil {
					t.Fatal(err)
				}
				err = f.c.sweepOwned(t.Context(), old, f.name, false)
				release()
				if err != nil {
					t.Fatal(err)
				}
			} else if _, err := f.c.Stop(t.Context(), f.call); err != nil {
				t.Fatal(err)
			}
			if old.Metadata.DeletionTimestamp == nil {
				t.Fatal("original not retired")
			}
			stoppedContainers(t, old)
			if err := f.c.writers.retireCandidate(t.Context(), old); err != nil || f.api.pod != nil {
				t.Fatal("retire", err)
			}
			if _, err := f.c.Launch(t.Context(), f.call); err != nil || f.api.pod.Metadata.UID == old.Metadata.UID {
				t.Fatal("cold launch", err)
			}
			j.parent.UID = f.api.pod.Metadata.UID
			_, before, _ := f.c.store.Parking(f.name)
			s := f.status(t, "")
			if _, after, _ := f.c.store.Parking(f.name); before != after {
				t.Fatal("lookup rewrote journal")
			}
			switch tc {
			case "lost", "replacement":
				if s.CanPark || sendWork(a, "PUT") == 201 || j.creates != 1 {
					t.Fatal("reused unresolved identity")
				}
				return
			case "surviving-worker":
				if s.CanPark {
					t.Fatal("unobserved worker")
				}
				j.worker = nil
				s = f.status(t, "")
			case "new-job":
				if sendWork(a, "PUT") != 201 {
					t.Fatal("new job refused")
				}
				s = f.status(t, "")
			}
			if !s.CanPark || f.apply(t, "park", "second-pause", s).State != "parking" {
				t.Fatal("old job pins blocked new pod")
			}
			j.worker = nil
			f.retire(t, f.api.pod)
			if tc == "history" && (f.status(t, "pause").State != "parked" || f.status(t, "first-return").State != "running") {
				t.Fatal("lost receipts")
			}
		})
	}
}
