// Only the candidate understands the controller-level idle policy.
package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func TestIdleUpgrade(t *testing.T) {
	f, cfg := openHandoff(t, 1, `"disableIdleEviction":true,`)
	if !cfg.DisableIdleEviction {
		t.Fatal("idle opt-in missing")
	}
	f.c.disableIdleEviction = cfg.DisableIdleEviction
	// Changing the pool timer would change the execution revision. A different
	// Service UID must also remain unable to claim this parked workspace.
	owner := leadership.Metadata{Name: "controller", UID: "service"}
	changed := strings.Replace(parkingPool, "{", `{"idleMinutes":0,`, 1)
	other, _, err := loadPools(map[string]json.RawMessage{"tools": json.RawMessage(changed)}, owner, f.c.releaseRevision)
	if err != nil {
		t.Fatal(err)
	}
	original := f.c.pools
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
	resumeHandoff(t, f, "pause", "resume")

	p := f.api.pod
	f.c.activity[f.name] = activityEntry{last: time.Now().Add(-24 * time.Hour)}
	if err := f.c.sweepOwned(t.Context(), p, f.name, false); err != nil || f.c.client.(*handoffAPI).deleteAttempts != 0 {
		t.Fatalf("idle eviction after upgrade: %v", err)
	}
	if r := f.apply(t, "park", "again", f.status(t, "")); r.State != "parking" {
		t.Fatalf("explicit Park failed: %#v", r)
	}
	f.retire(t, p)
	savePark(t, f, "again")
}
