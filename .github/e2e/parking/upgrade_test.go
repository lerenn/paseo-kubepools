// Only the candidate understands the controller-level idle policy.
package controller

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
)

func TestIdleUpgrade(t *testing.T) {
	f, cfg := openHandoff(t, 1, "after")
	if !cfg.DisableIdleEviction {
		t.Fatal("idle opt-in missing")
	}
	f.c.disableIdleEviction = cfg.DisableIdleEviction
	original := f.c.pools
	rejectRestore(t, f, "drift")
	if cfg.Workloads != nil {
		rejectRestore(t, f, "omitted")
		omitted, pinned := f.c.pools["tools"], original["tools"]
		if omitted.settingsRevision != pinned.settingsRevision || omitted.executionRevision == pinned.executionRevision {
			t.Fatal("missing explicit zero did not isolate execution drift")
		}
	}
	readRelease(t, f, "after")
	// Changing the pool timer would change the execution revision. A different
	// Service UID must also remain unable to claim this parked workspace.
	owner := leadership.Metadata{Name: "controller", UID: "service"}
	changed := strings.Replace(string(cfg.Pools["tools"]), "{", `{"idleMinutes":0,`, 1)
	other, _, err := loadPools(map[string]json.RawMessage{"tools": json.RawMessage(changed)}, owner, f.c.releaseRevision)
	if err != nil {
		t.Fatal(err)
	}
	f.c.pools = other
	if s := f.status(t, ""); s.State != "parked" || s.CanRequeue {
		t.Fatalf("pool drift accepted: %#v", s)
	}
	f.c.pools = original
	f.c.writers.serviceUID = "other"
	if _, _, err := f.c.parkingRecord(f.name); err == nil {
		t.Fatal("foreign owner accepted")
	}
	f.c.writers.serviceUID = owner.UID
	resumeHandoff(t, f, "pause", "resume", true)

	p := f.api.pod
	f.c.activity[f.name] = activityEntry{last: time.Now().Add(-24 * time.Hour)}
	if err := f.c.sweepOwned(t.Context(), p, f.name, false); err != nil || f.c.client.(*handoffAPI).deleteAttempts != 0 {
		t.Fatalf("idle eviction after upgrade: %v", err)
	}
	if f.c.stale(p, "worker", f.name) != nil || f.c.replacements.has(f.name) {
		t.Fatal("stable runtime scheduled a replacement")
	}
	if cfg.Workloads != nil {
		readRelease(t, f, "omitted")
		item := f.c.stale(p, "worker", f.name)
		if item == nil || item.Reason != "ProfileChanged" {
			t.Fatal("missing explicit zero accepted on running writer")
		}
		readRelease(t, f, "after")
	}
	writerUID := p.Metadata.UID
	if r := f.apply(t, "park", "again", f.status(t, "")); r.State != "parking" {
		t.Fatalf("explicit Park failed: %#v", r)
	}
	f.retire(t, p)
	savePark(t, f, "again")
	record, _, err := f.c.parkingRecord(f.name)
	if err != nil || len(record.History) != 3 || record.History[1].ID != "resume" ||
		len(record.Ready) != 1 || record.Ready[0].OperationID != record.History[1].ID || record.Ready[0].PodUID != writerUID {
		t.Fatal("missing operation-specific Ready evidence")
	}
}

func TestCompatibleRollback(t *testing.T) {
	f, _ := openHandoff(t, 2, "restored")
	before, n := f.journal(t)
	if got := f.status(t, "resume"); got.State != "running" || got.CanPark || got.CanRequeue {
		t.Fatal("lost historical Ready receipt")
	}
	if after, m := f.journal(t); n != m || !bytes.Equal(before, after) {
		t.Fatal("history lookup changed the journal")
	}
	resumeHandoff(t, f, "again", "rollback", true)
}

// An old binary may be restored only before any new-format write. Exercise
// this window with the original session inode and unmodified old record.
func TestPreWrite(t *testing.T) {
	f, _ := openHandoff(t, 1, "after")
	before, n := f.journal(t)
	if !f.status(t, "").CanRequeue || f.status(t, "pause").State != "parked" {
		t.Fatal("old parked record unreadable")
	}
	if after, m := f.journal(t); n != m || !bytes.Equal(before, after) {
		t.Fatal("candidate changed the rollback journal")
	}
}

// A changed release or omitted pool field must not rewrite a parked journal,
// even on an explicit Resume with the latest observed revision.
func rejectRestore(t *testing.T, f *manualFixture, input string) {
	t.Helper()
	body, seq := f.journal(t)
	readRelease(t, f, input)
	held := f.status(t, "")
	if held.State != "parked" || held.CanRequeue || held.CanPark || held.HoldReason != "queue_unavailable" {
		t.Fatal("different release did not block restore")
	}
	if err := f.h.parking.Apply(t.Context(), "worker", f.name, parking.Operation{
		ID: "rejected", Action: "requeue", ExpectedRevision: held.Revision,
	}); err == nil {
		t.Fatal("incompatible restore accepted")
	}
	if after, n := f.journal(t); n != seq || !bytes.Equal(body, after) || f.api.creates != 1 || f.api.pod != nil {
		t.Fatal("incompatible restore changed the journal or writer")
	}
}
