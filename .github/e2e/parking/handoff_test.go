// Compiled into both controller test binaries by warm-session-e2e.
// Each phase starts in a separate process with the same on-disk session store.
package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
	"github.com/lerenn/paseo-kubepools/internal/poolconfig"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

// Capture the actual create request before the synthetic API assigns a new UID.
type handoffAPI struct {
	*parkingAPI
	body           []byte
	shape          string
	stamp          string
	stamped        bool
	wantStamp      string
	deleteAttempts int
}

func (a *handoffAPI) CreateWorkspace(ctx context.Context, obj any) (*leadership.WorkspacePod, error) {
	// Compare the typed pre-stamp body byte for byte across both versions.
	// Never mutate the request that is about to be stored by the synthetic API.
	canonical := obj.(podspec.Pod)
	canonical.Metadata.Annotations = maps.Clone(canonical.Metadata.Annotations)
	const key = "paseo.dev/parking-launch"
	a.stamp, a.stamped = canonical.Metadata.Annotations[key]
	delete(canonical.Metadata.Annotations, key)
	a.body, a.shape = wireJSON(canonical), revision(canonical)
	// These are the three retained claims in render.mjs, with newManual's
	// fixed UIDs. Keep this independent of the controller's claim selection.
	a.wantStamp = revision([]any{canonical, map[string]string{
		"data": "uid-data", "sessions": "uid-sessions", "trees": "uid-trees",
	}})
	return a.parkingAPI.CreateWorkspace(ctx, obj)
}

func (a *handoffAPI) DeleteWorkspace(ctx context.Context, pod *leadership.WorkspacePod, rv bool) error {
	a.deleteAttempts++
	return a.parkingAPI.DeleteWorkspace(ctx, pod, rv)
}

func openHandoff(t *testing.T, previousCreates int, release string) (*manualFixture, controllerConfig) {
	t.Helper()
	f := newManual(t, parkingPool)
	f.root = "sessions"
	s, err := sessionstorage.Open(f.root, uint32(os.Getuid()), uint32(os.Getgid()), sessionstorage.SyncDirectory)
	if err != nil {
		t.Fatal(err)
	}
	f.c.store, f.c.writers.slots, f.c.replacements = s, s, newReplacementQueue(s)
	f.api.creates = previousCreates // Continue the fixture's Pod UID sequence.
	f.c.client = &handoffAPI{parkingAPI: f.api}
	if err := s.CheckInstanceKeys(); err != nil {
		t.Fatal(err)
	}
	if err := f.c.checkInstanceKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Initialize(); err != nil {
		t.Fatal(err)
	}

	return f, readRelease(t, f, release)
}

// Read the rendered inputs verbatim. Re-marshalling the pool could change its revision.
func readRelease(t *testing.T, f *manualFixture, release string) controllerConfig {
	t.Helper()
	raw, err := os.ReadFile(release + ".json")
	if err != nil {
		t.Fatal(err)
	}
	podRevision, err := os.ReadFile(release + ".revision")
	if err != nil {
		t.Fatal(err)
	}
	if err := poolconfig.Validate(raw, false); err != nil {
		t.Fatal(err)
	}
	var cfg controllerConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	owner := leadership.Metadata{Name: "controller", UID: "service"}
	f.c.releaseRevision = string(podRevision)
	f.c.pools, _, err = loadPools(cfg.Pools, owner, f.c.releaseRevision)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workloads != nil {
		if err := cfg.Workloads.validate(f.c.pools); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func sessionNote(f *manualFixture) string {
	return filepath.Join(f.root, "slots", f.name, f.name, "codex", "sessions", "note")
}

func savePark(t *testing.T, f *manualFixture, id string) {
	t.Helper()
	s := f.status(t, "")
	if !s.CanRequeue || s.Operation == nil || s.Operation.ID != id || f.api.pod != nil || f.api.deletes != 1 {
		t.Fatalf("incomplete Park: %#v", s)
	}
	if err := os.WriteFile(id+".revision", []byte(s.Revision), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBeforeIdleUpgrade(t *testing.T) {
	if err := os.Mkdir("sessions", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod("sessions", os.ModeSetgid|0700); err != nil {
		t.Fatal(err)
	}
	f, _ := openHandoff(t, 0, "before")
	if _, err := f.c.Launch(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionNote(f), []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	f.park(t)
	savePark(t, f, "pause")
	created := f.c.client.(*handoffAPI)
	r, _, err := f.c.parkingRecord(f.name)
	if created.stamped {
		t.Fatal("previous release unexpectedly stamped the original launch")
	}
	if err != nil || created.shape == "" || r.Launch.Shape != created.shape || f.api.creates != 1 {
		t.Fatalf("initial launch shape mismatch: %v", err)
	}
	if err := os.WriteFile("original.json", created.body, 0600); err != nil {
		t.Fatal(err)
	}
}

func resumeHandoff(t *testing.T, f *manualFixture, parked, resume string, expectStamp bool) {
	t.Helper()
	creates := f.api.creates
	want, err := os.ReadFile(parked + ".revision")
	if err != nil {
		t.Fatal(err)
	}
	s := f.status(t, "")
	if s.Revision != string(want) || !s.CanRequeue || s.Operation == nil || s.Operation.ID != parked {
		t.Fatalf("lost parked identity: %#v", s)
	}
	before, _, err := f.c.parkingRecord(f.name)
	if err != nil || before.Launch.ServiceUID != "service" || before.Launch.Session == 0 {
		t.Fatalf("lost ownership: %v", err)
	}
	if _, err := f.c.Launch(t.Context(), f.call); err == nil || f.api.creates != creates {
		t.Fatal("automatic launch while parked")
	}
	if r := f.apply(t, "requeue", resume, s); r.State != "restoring" || f.status(t, resume).State != "running" {
		t.Fatalf("Requeue failed: %#v", r)
	}
	next, _, err := f.c.parkingRecord(f.name)
	if err != nil || !next.Launch.matches(f.c, f.api.pod) || next.Launch.PodUID == before.Launch.PodUID ||
		next.Launch.Session != before.Launch.Session || f.api.creates != creates+1 || f.api.deletes != 0 {
		t.Fatalf("unexpected writer or session change: %v", err)
	}
	created := f.c.client.(*handoffAPI)
	if created.stamped != expectStamp || expectStamp && created.stamp != created.wantStamp {
		t.Fatal("unexpected or invalid parking launch digest on resume")
	}
	original, err := os.ReadFile("original.json")
	if err != nil || !bytes.Equal(original, created.body) || created.shape != before.Launch.Shape ||
		next.Launch.Shape != before.Launch.Shape || f.api.pod.Metadata.Annotations[instanceRevisionAnnotation] != f.c.releaseRevision {
		t.Fatalf("launch shape changed: %v", err)
	}
	note, err := os.ReadFile(sessionNote(f))
	if err != nil || string(note) != "retained" || !f.status(t, "").CanPark || f.status(t, "pause").State != "parked" {
		t.Fatalf("session or operation history lost: %v", err)
	}
}

func TestIdleRollback(t *testing.T) {
	// This is a separate store. No new writer has touched its history.
	f, _ := openHandoff(t, 1, "before")
	body, _, err := f.c.store.Parking(f.name)
	if err != nil || bytes.Contains(body, []byte(`"Ready"`)) {
		t.Fatal("cannot start an old writer on an extended journal")
	}
	resumeHandoff(t, f, "pause", "rollback", false)
}
