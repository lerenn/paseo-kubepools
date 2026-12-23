package controller

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func TestControllerIdleEviction(t *testing.T) {
	owner := leadership.Metadata{Name: "controller", UID: "service"}
	base := strings.Replace(parkingPool, "{", `{"warmPoolSizing":{"min":1,"max":6},`, 1)
	load := func(policy, pool string) *Controller {
		t.Helper()
		var cfg controllerConfig
		if err := json.Unmarshal([]byte(`{`+policy+`"pools":{"standard":`+pool+`}}`), &cfg); err != nil {
			t.Fatal(err)
		}
		pools, _, err := loadPools(cfg.Pools, owner, "")
		if err != nil {
			t.Fatal(err)
		}
		return &Controller{
			disableIdleEviction: cfg.DisableIdleEviction,
			pools:               pools,
			principals:          map[string]Principal{"worker": {Pools: []string{"standard"}}},
			writers:             writerManager{serviceName: owner.Name, serviceUID: owner.UID},
			replacements:        newReplacementQueue(&memoryJournal{}),
			crashes:             newCrashTracker(time.Now),
		}
	}
	warmRevision := func(c *Controller) string {
		pool := c.pools["standard"]
		if !pool.dynamicWarm || pool.warmCount != 6 {
			t.Fatal("warm sizing changed")
		}
		w := warmPool{controller: c}
		id, _, _ := w.revision(&warmInventory{principal: "worker", name: "standard", pool: pool}, "same")
		return id
	}
	previous := load("", base)
	retain := load(`"disableIdleEviction":true,`, base)
	if previous.pools["standard"].idle != 120*time.Minute || warmRevision(previous) != warmRevision(retain) {
		t.Fatal("unexpected default or changed warm identity")
	}
	zero := load("", strings.Replace(base, "{", `{"idleMinutes":0,`, 1))
	if zero.pools["standard"].idle != 0 {
		t.Fatal("explicit zero must disable the pool timer")
	}

	// Simulate a day without activity. Use the client error to detect any deletion attempt.
	check := func(c *Controller, phase string, wantDelete bool) {
		t.Helper()
		pod := &leadership.WorkspacePod{}
		pod.Metadata.Name = c.workspaceName(Request{Principal: "worker", Workspace: "ws"})
		pod.Metadata.UID = "pod"
		pod.Metadata.Labels = map[string]string{managedLabel: managedBy, instanceLabel: owner.Name, principalLabel: "worker"}
		pod.Metadata.Annotations = map[string]string{
			poolAnnotation: "standard", executionRevisionAnnotation: c.pools["standard"].executionRevision,
			settingsAnnotation: c.pools["standard"].settingsRevision,
		}
		pod.Metadata.Owners = []leadership.Owner{{UID: owner.UID}}
		pod.Status.Phase = phase
		attempt := errors.New("delete attempted")
		c.client = &deletionTestClient{pod: pod, err: attempt}
		c.activity = map[string]activityEntry{pod.Metadata.Name: {last: time.Now().Add(-24 * time.Hour)}}
		err := c.sweepOwned(t.Context(), pod, pod.Metadata.Name, false)
		if wantDelete && !errors.Is(err, attempt) || !wantDelete && err != nil {
			t.Fatalf("%s: expected deletion attempt %v, got %v", phase, wantDelete, err)
		}
	}
	check(previous, "Running", true)
	check(load(`"disableIdleEviction":false,`, base), "Running", true)
	check(zero, "Running", false)
	check(retain, "Running", false)
	check(retain, "Failed", true)
}
