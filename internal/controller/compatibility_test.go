package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

// Use the actual pool decoder and Pod builder, including field order and
// the distinction between an explicit zero and an absent field.
type releaseInputs struct {
	version, image, relay string
	docker, omitZero      bool
}

func previousInputs(docker bool) releaseInputs {
	relay := "standard.invalid/agent@sha256:" + strings.Repeat("2", 64)
	if docker {
		relay = "privileged.invalid/proxy@sha256:" + strings.Repeat("3", 64)
	}
	return releaseInputs{"0.9.34", "release.invalid/runtime@sha256:" + strings.Repeat("1", 64), relay, docker, false}
}

func (in releaseInputs) configure(t *testing.T, f *manualFixture) {
	t.Helper()
	raw := strings.Replace(parkingPool, "relay:test", in.relay, 1)
	count := `"warmPoolCount":0,`
	if in.omitZero {
		count = ""
	}
	raw = strings.Replace(raw, `"warmPoolCount":1,`, count, 1)
	if in.docker {
		raw = strings.Replace(raw, "{", `{"docker":{"enabled":true,"image":"docker:dind","socketGroup":1000},`, 1)
	}
	rev := fmt.Sprintf("%x", sha256.Sum256([]byte(in.version+":"+in.image)))
	pools, _, err := loadPools(map[string]json.RawMessage{"tools": json.RawMessage(raw)}, leadership.Metadata{Name: "controller", UID: "service"}, rev)
	if err != nil || pools["tools"].docker != in.docker || pools["tools"].warmCount != 0 {
		t.Fatal("invalid fixture", err)
	}
	f.c.pools, f.c.releaseRevision = pools, rev
	f.call.Body["privileged"] = wireJSON(in.docker)
}

type guardedAPI struct {
	*reservationAPI
	attempts int
}

func (a *guardedAPI) DeleteWorkspace(ctx context.Context, p *leadership.WorkspacePod, rv bool) error {
	a.attempts++
	return a.parkingAPI.DeleteWorkspace(ctx, p, rv)
}

func trackAssignment(f *manualFixture) *guardedAPI {
	a := &guardedAPI{reservationAPI: &reservationAPI{parkingAPI: f.api}}
	f.c.client, f.c.writers.client, f.c.warm.client = a, a, a
	return a
}

func expectCompatibilityHold(t *testing.T, err error) {
	t.Helper()
	var refused *Refusal
	if !errors.As(err, &refused) || refused.Status != 409 || refused.Retry || refused.Message != incompatibleAssignment().Message {
		t.Fatalf("wanted a non-retryable compatibility hold, got %v", err)
	}
}

func exerciseHeldAssignment(t *testing.T, f *manualFixture, a *guardedAPI) {
	t.Helper()
	c, p, ctx := f.c, f.api.pod, t.Context()
	before, n := f.journal(t)
	body := wireJSON(p)
	inode, err := c.store.SessionInode(f.name, p.Metadata.Name)
	if err != nil {
		t.Fatal(err)
	}
	c.activity[f.name] = activityEntry{last: time.Now().Add(-24 * time.Hour)}
	if err := c.sweep(ctx); err != nil || c.replacements.has(f.name) {
		t.Fatal("incompatible writer queued", err)
	}
	_, err = c.Status(ctx, f.call)
	expectCompatibilityHold(t, err)
	_, err = c.Launch(ctx, f.call)
	expectCompatibilityHold(t, err)
	_, err = c.Stop(ctx, f.call)
	expectCompatibilityHold(t, err)
	call := f.call
	call.PodPort = "8080"
	req := httptest.NewRequest("POST", "/", nil)
	release := func() { t.Fatal("stream admitted") }
	expectCompatibilityHold(t, c.Exec(httptest.NewRecorder(), req, call, release))
	expectCompatibilityHold(t, c.PortForward(httptest.NewRecorder(), req, call, release))
	s := f.status(t, "")
	if s.CanPark || s.HoldReason != "activity_unverified" {
		t.Fatal(s)
	}
	f.rejectPark(t, s.Revision)
	p.Status.Phase = "Failed"
	if err := c.sweep(ctx); err != nil || c.crashes.last(f.name) != nil {
		t.Fatal("failure retired incompatible writer", err)
	}
	p.Status.Phase = "Running"
	after, m := f.journal(t)
	got, err := c.store.SessionInode(f.name, p.Metadata.Name)
	h, loadErr := c.store.LoadHandoff()
	if err != nil || inode != got || loadErr != nil || len(h) != 0 || n != m || !bytes.Equal(before, after) ||
		!bytes.Equal(body, wireJSON(a.pod)) || a.creates != 1 || a.attempts != 0 {
		t.Fatal("held assignment, storage or journal mutated", err, loadErr)
	}
}

func TestCompatibilityRevisions(t *testing.T) {
	for _, docker := range []bool{false, true} {
		for _, change := range []string{"version", "image", "relay", "omit-zero", "add-zero", "legacy"} {
			t.Run(fmt.Sprintf("docker-%t/%s", docker, change), func(t *testing.T) {
				old := previousInputs(docker)
				next := old
				reason := "ProfileChanged"
				switch change {
				case "version", "legacy":
					next.version = "0.9.35-test.1"
					reason = "SandboxUpdated"
				case "image":
					next.image = "release.invalid/runtime@sha256:" + strings.Repeat("4", 64)
					reason = "SandboxUpdated"
				case "relay":
					next.relay = previousInputs(!docker).relay
				case "omit-zero":
					next.omitZero = true
				case "add-zero":
					old.omitZero = true
				}
				f := newManual(t, parkingPool)
				old.configure(t, f)
				f.call.parkingTarget = change != "legacy"
				f.launch(t)
				if change == "legacy" {
					delete(f.api.pod.Metadata.Annotations, launchStamp)
					f.call.parkingTarget = true
				}
				f.restart(t)
				next.configure(t, f)
				a := trackAssignment(f)
				if item := f.c.stale(a.pod, "worker", f.name); item == nil || item.Reason != reason {
					t.Fatalf("missed %s drift: %+v", change, item)
				}
				if old.omitZero != next.omitZero {
					annotations, pool := a.pod.Metadata.Annotations, f.c.pools["tools"]
					if annotations[settingsAnnotation] == "" || annotations[settingsAnnotation] != pool.settingsRevision ||
						annotations[executionRevisionAnnotation] == pool.executionRevision ||
						annotations[instanceRevisionAnnotation] != f.c.releaseRevision {
						t.Fatal("expected execution-only drift with equal, present settings")
					}
				}
				exerciseHeldAssignment(t, f, a)
				old.configure(t, f)
				if f.c.stale(a.pod, "worker", f.name) != nil {
					t.Fatal("matching render is stale")
				}
				f.launch(t)
				if _, err := f.c.Status(t.Context(), f.call); err != nil || f.status(t, "").CanPark != (change != "legacy") {
					t.Fatal("ordinary operation did not recover", err)
				}
				if _, err := f.c.Stop(t.Context(), f.call); err != nil || a.attempts != 1 || a.deletes != 1 {
					t.Fatal("matching Stop", err)
				}
			})
		}
	}
}

func TestCompatibilityWarmAssignment(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprint("linked-", linked), func(t *testing.T) {
			f, _ := warmFixture(t, linked)
			old := f.c.pools
			f.restart(t)
			previousInputs(false).configure(t, f)
			a := trackAssignment(f)
			exerciseHeldAssignment(t, f, a)
			if err := f.c.warm.tick(t.Context()); err != nil || a.attempts != 0 {
				t.Fatal("restart discarded an assignment", err)
			}
			f.c.pools, f.c.releaseRevision = old, ""
			f.launch(t)
			f.park(t)
			f.restart(t)
			if !f.status(t, "").CanRequeue || f.apply(t, "requeue", "resume", f.status(t, "")).State != "restoring" ||
				a.creates != 2 || a.pod.Metadata.Name != f.name {
				t.Fatal("warm session did not resume cold")
			}
		})
	}
}

func TestCompatibilityTemporaryWork(t *testing.T) {
	f, j, a := newJobs(t)
	before, n := f.journal(t)
	previousInputs(false).configure(t, f)
	if sendWork(a, "PUT") != 409 || j.creates != 0 {
		t.Fatal("incompatible writer started work")
	}
	if after, m := f.journal(t); n != m || !bytes.Equal(before, after) {
		t.Fatal("job intent appended")
	}
}

func TestCompatibilityReplacementRestart(t *testing.T) {
	for _, phase := range []string{"queued", "intent", "terminating", "retired", "missing", "different-uid", "warm", "legacy"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			old := previousInputs(false)
			next := old
			next.omitZero = true
			var f *manualFixture
			if phase == "warm" {
				f, _ = warmFixture(t, true)
			} else {
				f = newManual(t, parkingPool)
				old.configure(t, f)
				f.call.parkingTarget = phase != "legacy"
				f.launch(t)
			}
			a := trackAssignment(f)
			p := a.pod
			original, release := f.c.pools, f.c.releaseRevision
			next.configure(t, f)
			item := f.c.stale(p, "worker", f.name)
			if item == nil {
				t.Fatal("expected drift")
			}
			f.c.pools, f.c.releaseRevision = original, release
			if phase == "queued" {
				f.c.replacements.enqueue(*item)
			} else if err := f.c.store.SaveHandoff(*item); err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "terminating", "retired":
				if err := a.parkingAPI.DeleteWorkspace(ctx, p, true); err != nil {
					t.Fatal(err)
				}
				stoppedContainers(t, p)
				if phase == "retired" {
					if err := f.c.writers.retireCandidate(ctx, p); err != nil || a.pod != nil {
						t.Fatal("matching retirement", err)
					}
				}
			case "missing":
				a.pod = nil // vanished, session still bound
			case "different-uid":
				p.Metadata.UID = "other"
			}
			if phase != "queued" {
				f.restart(t)
			}
			next.configure(t, f)
			saved, err := f.c.store.LoadHandoff()
			if err != nil {
				t.Fatal(err)
			}
			before, n := f.journal(t)
			body := wireJSON(a.pod)
			bound, err := f.c.store.BoundPod(f.name)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.c.sweep(ctx); err != nil {
				t.Fatal(err)
			}
			if err := f.c.writers.retireWriters(ctx, func() error { return f.c.drainReplacements(ctx) }); err != nil {
				t.Fatal(err)
			}
			if _, err := f.c.Launch(ctx, f.call); err == nil {
				t.Fatal("incompatible handoff allowed launch")
			}
			got, err := f.c.store.LoadHandoff()
			after, m := f.journal(t)
			now, readErr := f.c.store.BoundPod(f.name)
			if err != nil || readErr != nil || !bytes.Equal(saved, got) || bound != now || n != m || !bytes.Equal(before, after) ||
				!bytes.Equal(body, wireJSON(a.pod)) || a.creates != 1 || a.attempts != 0 || f.c.crashes.last(f.name) != nil ||
				f.c.replacements.has(f.name) != (phase == "queued") {
				t.Fatal("replayed, released or changed held work", err, readErr)
			}
			// Returning to the original render cannot turn an old intent
			// into a fresh delete, even with no remaining drift.
			f.c.pools, f.c.releaseRevision = original, release
			if err := f.c.drainReplacements(ctx); err != nil || a.attempts != 0 {
				t.Fatal("deleted after rollback", err)
			}
			got, err = f.c.store.LoadHandoff()
			if err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "retired":
				if len(got) != 0 {
					t.Fatal("proved terminal handoff did not settle")
				}
				f.launch(t)
			case "queued":
				if f.c.replacements.has(f.name) || !f.status(t, "").CanPark {
					t.Fatal("obsolete request blocked matching writer")
				}
			default:
				if !bytes.Equal(saved, got) || len(got) == 0 {
					t.Fatal("unproved handoff was discarded")
				}
			}
		})
	}
}

func TestCompatibilityInterruptedPark(t *testing.T) {
	for _, docker := range []bool{false, true} {
		t.Run(fmt.Sprint("docker-", docker), func(t *testing.T) {
			ctx := t.Context()
			f := newManual(t, parkingPool)
			old := previousInputs(docker)
			old.configure(t, f)
			f.launch(t)
			p := f.api.pod
			inode, err := f.c.store.SessionInode(f.name, f.name)
			if err != nil || f.apply(t, "park", "pause", f.status(t, "")).State != "parking" {
				t.Fatal("initial Park", err)
			}
			stoppedContainers(t, p)
			before, n := f.journal(t)
			record, _, err := f.c.parkingRecord(f.name)
			if err != nil || record.Launch.Stamp != "" || record.State != "parking" {
				t.Fatal("expected legacy cold Park representation", err)
			}
			next := old
			next.omitZero = true
			f.restart(t)
			next.configure(t, f)
			if err := f.c.writers.retireCandidate(ctx, p); err != nil || f.api.pod != p {
				t.Fatal("finalizer removed across drift", err)
			}
			if got, err := f.c.store.SessionInode(f.name, f.name); err != nil || got != inode {
				t.Fatal("session moved", err)
			}
			old.configure(t, f)
			if err := f.c.writers.retireCandidate(ctx, p); err != nil || f.api.pod != nil {
				t.Fatal("compatible retirement did not finish", err)
			}
			parked := f.status(t, "")
			if !parked.CanRequeue {
				t.Fatal(parked)
			}
			f.restart(t)
			next.configure(t, f)
			if s := f.status(t, ""); s.State != "parked" || s.CanRequeue || s.HoldReason != "queue_unavailable" ||
				f.apply(t, "requeue", "held", parked).State == "restoring" {
				t.Fatal("incompatible resume", s)
			}
			if after, m := f.journal(t); n != m || !bytes.Equal(before, after) || f.api.creates != 1 || f.api.deletes != 1 {
				t.Fatal("cold Park changed across restart")
			}
			old.configure(t, f)
			if f.status(t, "").Revision != parked.Revision || f.apply(t, "requeue", "back", parked).State != "restoring" {
				t.Fatal("matching render could not resume old Park")
			}
			f.restart(t)
			if got, err := f.c.store.SessionInode(f.name, f.name); err != nil || got != inode || f.api.pod.Metadata.UID == p.Metadata.UID ||
				f.status(t, "pause").State != "parked" || f.status(t, "back").State != "running" || !f.status(t, "").CanPark {
				t.Fatal("session or historical receipts lost", err)
			}
		})
	}
}

func TestCompatibilityRetiredLaunch(t *testing.T) {
	f := newManual(t, parkingPool)
	old := previousInputs(false)
	old.configure(t, f)
	f.launch(t)
	a := trackAssignment(f)
	p := a.pod
	if _, err := f.c.Stop(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	stoppedContainers(t, p)
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || a.pod != nil {
		t.Fatal("ordinary retirement", err)
	}
	f.restart(t)
	next := old
	next.omitZero = true
	next.configure(t, f)
	before, n := f.journal(t)
	_, err := f.c.Launch(t.Context(), f.call)
	expectCompatibilityHold(t, err)
	if after, m := f.journal(t); n != m || !bytes.Equal(before, after) || a.creates != 1 || a.pod != nil {
		t.Fatal("retired launch overwritten")
	}
	old.configure(t, f)
	f.launch(t)
	if a.creates != 2 || !f.status(t, "").CanPark {
		t.Fatal("matching launch did not recover")
	}
}

func TestCompatibilityPreviousStandby(t *testing.T) {
	// Approval to retain a previous standby through a rotation cannot
	// authorize a new assignment if the Pod revision itself differs.
	old := previousInputs(false)
	next := old
	next.version = "0.9.35-test.1"
	f := newManual(t, parkingPool)
	old.configure(t, f)
	previous := f.c.releaseRevision
	w, inventory, _ := rotationFixture(t, 1, "one")
	inventory.name, inventory.principal, inventory.pool = f.call.Pool, f.call.Principal, f.c.pools[f.call.Pool]
	w.controller = f.c
	w.set(inventory)
	entry := &inventory.reservations[0]
	prior, err := inventory.pool.build(f.name, f.call.Principal, f.call.Body, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := rotationPod(prior, entry.id, true)
	p.Metadata.Labels[instanceLabel] = f.c.writers.serviceName
	p.Metadata.Labels[principalLabel] = f.call.Principal
	p.Metadata.Labels[poolLabel] = f.call.Pool
	p.Metadata.Owners[0].UID = f.c.writers.serviceUID
	rev, components, _ := w.revision(inventory, "")
	p.Metadata.Annotations[poolRevision] = rev
	for k, v := range components {
		p.Metadata.Annotations[k] = v
	}
	next.configure(t, f)
	f.c.warmPreviousRevision = previous
	inventory.pool = f.c.pools[f.call.Pool]
	entry.staged, err = inventory.pool.build(f.name, f.call.Principal, f.call.Body, nil)
	if err != nil {
		t.Fatal(err)
	}
	rev, components, _ = w.revision(inventory, "")
	if !w.compatiblePrevious(&p, warmMismatch(&p, entry.staged, rev, components), components) {
		t.Fatal("expected a retained previous standby")
	}
	api := &standbyLookup{pod: p}
	w.client = api
	claimed, _, outcome, err := w.claim(t.Context(), f.call, inventory.pool, f.name, entry.staged, "")
	if err != nil || outcome != "incompatible" || claimed != nil || api.claims != 0 {
		t.Fatal("previous runtime bound before release check", outcome, err)
	}
}

type lateAssignment struct {
	*reservationAPI
	lookups int
}

func (a *lateAssignment) ListWorkspacePods(ctx context.Context, selector string) ([]leadership.WorkspacePod, error) {
	if strings.Contains(selector, assignmentLabel+"=") {
		a.lookups++
		if a.lookups == 1 {
			return nil, nil
		}
	}
	return a.reservationAPI.ListWorkspacePods(ctx, selector)
}

func TestCompatibilityRecoveredClaim(t *testing.T) {
	old, api := warmFixture(t, false)
	f := newManual(t, parkingPool)
	late := &lateAssignment{reservationAPI: api}
	f.c.client, f.c.warm.client = late, late
	if old.name != f.name || old.c.pools["tools"].settingsRevision == f.c.pools["tools"].settingsRevision {
		t.Fatal("expected same assignment under different pool revisions")
	}
	if err := f.c.store.PrepareSlot(api.pod.Metadata.Name); err != nil {
		t.Fatal(err)
	}
	defer f.c.store.Created(api.pod.Metadata.Name)
	_, err := f.c.Launch(t.Context(), f.call)
	expectCompatibilityHold(t, err)
	bound, err := f.c.store.BoundPod(f.name)
	if _, n := f.journal(t); err != nil || bound != "" || n != 0 || late.lookups != 2 || api.creates != 1 || api.deletes != 0 {
		t.Fatal("recovered incompatible claim activated or replaced", err, late.lookups)
	}
}
