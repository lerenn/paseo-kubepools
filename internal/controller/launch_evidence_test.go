package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
	"github.com/lerenn/paseo-kubepools/internal/parking"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

func TestBuiltInParkingRequiresLocalAuthority(t *testing.T) {
	for _, missing := range []string{"lease", "leader", "session", "service", "gateway"} {
		t.Run(missing, func(t *testing.T) {
			f := newManual(t, parkingPool)
			switch missing {
			case "lease":
				f.h.leader = nil
			case "leader":
				f.c.leader = nil
			case "session":
				f.c.store = nil
			case "service":
				f.c.writers.serviceUID = ""
			case "gateway":
				f.h.allowDirect = true
			}
			if _, err := configureManual(f.h, f.c); err == nil {
				t.Fatal("missing prerequisite accepted")
			}
		})
	}
}

// Re-open the on-disk fixture with a fresh controller, leader, locks and empty
// warm inventory. Only the API fixtures, pool definitions and storage survive.
func (f *manualFixture) restart(t *testing.T) {
	t.Helper()
	store, err := sessionstorage.Open(f.root, uint32(os.Getuid()), uint32(os.Getgid()), sessionstorage.SyncDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(); err != nil {
		t.Fatal(err)
	}
	next := newManual(t, parkingPool)
	next.c.store, next.c.writers.slots, next.c.replacements = store, store, newReplacementQueue(store)
	next.c.client, next.c.writers.client, next.c.warm.client = f.c.client, f.c.writers.client, f.c.warm.client
	next.c.pools, next.c.releaseRevision = f.c.pools, f.c.releaseRevision
	f.c, f.h = next.c, next.h
}

func (f *manualFixture) launch(t *testing.T) {
	t.Helper()
	if _, err := f.c.Launch(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
}

func (f *manualFixture) journal(t *testing.T) ([]byte, int) {
	t.Helper()
	raw, n, err := f.c.store.Parking(f.name)
	if err != nil {
		t.Fatal(err)
	}
	return raw, n
}

func (f *manualFixture) rejectPark(t *testing.T, revision string) {
	t.Helper()
	before, n := f.journal(t)
	creates, deletes := f.api.creates, f.api.deletes
	op := parking.Operation{ID: "refused", Action: "park", ExpectedRevision: revision}
	if err := f.h.parking.Apply(t.Context(), "worker", f.name, op); err == nil {
		t.Fatal("unsafe park accepted")
	}
	after, m := f.journal(t)
	if n != m || !bytes.Equal(before, after) || f.api.deletes != deletes || f.api.creates != creates ||
		f.api.pod == nil || f.api.pod.Metadata.DeletionTimestamp != nil {
		t.Fatal("refusal changed writer or journal")
	}
}

func TestParkingTargetBridge(t *testing.T) {
	f := newManual(t, parkingPool)
	put := func(values ...string) {
		body := maps.Clone(f.call.Body)
		body["profile"] = wireJSON(f.call.Pool)
		body["manualParking"] = wireJSON(true) // untrusted body field
		body["unused"] = wireJSON("must-never-be-stored")
		r := httptest.NewRequest(http.MethodPut, "/v1/sandboxes/"+f.call.Workspace, bytes.NewReader(wireJSON(body)))
		r.Header.Set(apiHeader, "2")
		r.Header.Set("X-Paseo-Backend-Principal", "worker")
		for _, value := range values {
			r.Header.Add("X-Paseo-Parking-Target", value)
		}
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{"client.example.test"}}}}}
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code/100 != 2 {
			t.Fatalf("PUT: %d %s", w.Code, w.Body)
		}
	}
	for _, values := range [][]string{nil, {"other"}, {f.call.Workspace, f.call.Workspace}} {
		put(values...)
		if _, n := f.journal(t); n != 0 {
			t.Fatal("unverified target bound proof")
		}
		if s := f.status(t, ""); s.CanPark || s.HoldReason != "activity_unverified" {
			t.Fatal(s)
		}
	}
	f.restart(t)
	put(f.call.Workspace)
	raw, n := f.journal(t)
	if n != 1 || bytes.Contains(raw, []byte("must-never-be-stored")) || !f.status(t, "").CanPark {
		t.Fatal("verified retry did not bind the exact existing launch")
	}
	put(f.call.Workspace)
	if _, m := f.journal(t); m != n || f.api.creates != 1 {
		t.Fatal("duplicate launch proof")
	}
	f.restart(t)
	f.park(t)
	before := f.status(t, "")
	f.restart(t)
	if s := f.status(t, ""); !s.CanRequeue || s.Revision != before.Revision {
		t.Fatal(s)
	}
	if r := f.apply(t, "requeue", "back", before); r.State != "restoring" {
		t.Fatal(r)
	}
	f.restart(t)
	if !f.status(t, "").CanPark || f.status(t, "back").State != "running" {
		t.Fatal("resume proof lost")
	}
}

func TestLegacyLaunchCannotBeInferred(t *testing.T) {
	for _, cause := range []string{"no-stamp", "empty", "wrong-case", "other-render", "job-only", "claim-reused"} {
		t.Run(cause, func(t *testing.T) {
			f := newManual(t, parkingPool)
			f.call.parkingTarget = false
			f.launch(t)
			p := f.api.pod
			switch cause {
			case "no-stamp":
				delete(p.Metadata.Annotations, launchStamp)
			case "empty":
				p.Metadata.Annotations[launchStamp] = ""
			case "wrong-case":
				p.Metadata.Annotations[launchStamp] = strings.Repeat("A", 64)
			case "other-render":
				p.Metadata.Annotations[launchStamp] = strings.Repeat("a", 64)
			case "claim-reused":
				f.api.claims["trees"].Metadata.UID = "other"
			case "job-only":
				delete(p.Metadata.Annotations, launchStamp)
				r := parkingRecord{State: "running", Launch: coldLaunch{Principal: "worker", Sandbox: f.name, Pool: "tools", ServiceUID: "service", PodUID: p.Metadata.UID},
					Jobs: []jobPin{{Pod: f.name, ParentUID: p.Metadata.UID, Label: "example", Name: "task", UID: "job"}}}
				if err := f.c.record(t.Context(), f.name, 0, r); err != nil {
					t.Fatal(err)
				}
			}
			f.restart(t)
			f.call.parkingTarget = true
			f.launch(t)
			s := f.status(t, "")
			if s.CanPark || s.HoldReason != "activity_unverified" {
				t.Fatal(s)
			}
			f.rejectPark(t, s.Revision)
			if f.api.creates != 1 || f.api.deletes != 0 {
				t.Fatal("forced adoption")
			}
		})
	}
}

func TestLegacyResumeRemainsVerifiable(t *testing.T) {
	f := newManual(t, parkingPool)
	f.launch(t)
	f.park(t)
	raw, _ := f.journal(t)
	if bytes.Contains(raw, []byte(`"Stamp"`)) || bytes.Contains(raw, []byte(`"Warm"`)) {
		t.Fatal("cold Park wire shape changed")
	}
	if r := f.apply(t, "requeue", "legacy", f.status(t, "")); r.State != "restoring" {
		t.Fatal(r)
	}
	record, seq, err := f.c.parkingRecord(f.name)
	if err != nil {
		t.Fatal(err)
	}
	// Model an old controller's completed, fully pinned Resume.
	record.Launch.Stamp = ""
	delete(f.api.pod.Metadata.Annotations, launchStamp)
	if err := f.c.record(t.Context(), f.name, seq, record); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	s := f.status(t, "")
	if !s.CanPark {
		t.Fatal("legacy restore pins discarded")
	}
	f.api.pod.Metadata.Annotations[launchStamp] = ""
	f.rejectPark(t, s.Revision)
}

type reservationAPI struct {
	*parkingAPI
	duplicate bool
}

func (a *reservationAPI) ListWorkspacePods(_ context.Context, selector string) ([]leadership.WorkspacePod, error) {
	if a.pod == nil {
		return nil, nil
	}
	labels := a.pod.Metadata.Labels
	if _, key, ok := strings.Cut(selector, assignmentLabel+"="); ok && labels[assignmentLabel] != key {
		return nil, nil
	}
	out := []leadership.WorkspacePod{*a.pod}
	if a.duplicate {
		out = append(out, *a.pod)
	}
	return out, nil
}

func (a *reservationAPI) ClaimWorkspace(_ context.Context, p *leadership.WorkspacePod, labels, annotations map[string]string) (*leadership.WorkspacePod, error) {
	if p.Metadata.UID != a.pod.Metadata.UID || p.Metadata.ResourceVersion != a.pod.Metadata.ResourceVersion || a.pod.Metadata.Labels[assignmentLabel] != "" {
		return nil, leadership.ErrConflict
	}
	maps.Copy(a.pod.Metadata.Labels, labels)
	maps.Copy(a.pod.Metadata.Annotations, annotations)
	a.pod.Metadata.ResourceVersion = "6"
	return a.pod, nil
}

func warmFixture(t *testing.T, linked bool) (*manualFixture, *reservationAPI) {
	t.Helper()
	pool := strings.Replace(parkingPool, `"container":`, `"repository":{"claimName":"trees","basePath":"/src","subPath":"source"},"container":`, 1)
	f := newManual(t, pool)
	a := &reservationAPI{parkingAPI: f.api}
	c := f.c
	c.warm.client, c.client, c.writers.client = a, a, a
	c.warm.inventory = map[string]*warmInventory{}
	c.warm.create, c.warm.report = c.createWithSlot, c.reportPod
	id := strings.Repeat("c", 32)
	entry := map[string]any{"id": id, "root": "/workspace/demo", "claimed": false}
	if linked {
		entry["gitDir"] = "/src/org/project/.git"
		f.call.Body["gitDir"] = wireJSON(entry["gitDir"])
		f.call.Body["git"] = wireJSON(map[string]string{"layout": "linked", "admin": id})
	}
	f.call.Identity.WorkspaceKey = lifecycle.WorkspaceKey(f.call.Workspace)
	inventory := Request{Principal: "worker", Pool: "tools", Body: map[string]json.RawMessage{
		"credentialRevision": wireJSON(strings.Repeat("a", 64)), "reservations": wireJSON([]any{entry}),
	}}
	if _, err := c.PublishPool(t.Context(), inventory); err != nil {
		t.Fatal(err)
	}
	if a.pod == nil || slotWorkspace(a.pod) != "" || !tokenHash.MatchString(a.pod.Metadata.Annotations[launchStamp]) {
		t.Fatal("unverified standby")
	}
	if _, n := f.journal(t); n != 0 {
		t.Fatal("inventory bound parking")
	}
	physical := a.pod.Metadata.Name
	result, err := c.Launch(t.Context(), f.call)
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["start"].(map[string]any)["warm"] != true ||
		a.creates != 1 || a.pod.Metadata.Name != physical || physical == f.name || slotWorkspace(a.pod) != f.name {
		t.Fatal("workspace PUT bypassed the available standby")
	}
	return f, a
}

func TestClaimedWarmParkAndColdResume(t *testing.T) {
	for _, layout := range []string{"none", "linked"} {
		t.Run(layout, func(t *testing.T) {
			f, a := warmFixture(t, layout == "linked")
			old := a.pod
			inode, err := f.c.store.SessionInode(f.name, old.Metadata.Name)
			if err != nil {
				t.Fatal(err)
			}
			note := filepath.Join("codex", "sessions", "note")
			if err := os.WriteFile(filepath.Join(f.root, "slots", old.Metadata.Name, f.name, note), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			if layout == "linked" && !strings.HasPrefix(old.Metadata.Annotations[gitAdminAnnotation], "paseo-sandbox-reserved/") {
				t.Fatal("expected staged admin")
			}
			f.restart(t)
			f.park(t)
			if _, n, err := f.c.store.Parking(old.Metadata.Name); err != nil || n != 0 {
				t.Fatal("used physical key for journal")
			}
			f.restart(t)
			if got := f.apply(t, "requeue", "back", f.status(t, "")); got.State != "restoring" {
				t.Fatal(got)
			}
			if a.pod.Metadata.Name != f.name || a.pod.Metadata.UID == old.Metadata.UID || a.pod.Metadata.Labels[poolLabel] != "" ||
				a.pod.Metadata.Labels[assignmentLabel] != "" || a.creates != 2 || a.deletes != 1 {
				t.Fatal("wrong restored writer")
			}
			if layout == "linked" && !strings.HasPrefix(a.pod.Metadata.Annotations[gitAdminAnnotation], "worktrees/") {
				t.Fatal("replayed standby admin")
			}
			if got, err := f.c.store.SessionInode(f.name, f.name); err != nil || got != inode {
				t.Fatal("new session created")
			}
			if data, err := os.ReadFile(filepath.Join(f.root, "slots", f.name, f.name, note)); err != nil || string(data) != "keep" {
				t.Fatal("lost session")
			}
			f.restart(t)
			if !f.status(t, "").CanPark || f.status(t, "pause").State != "parked" {
				t.Fatal("lost history or next cycle")
			}
		})
	}
}

func TestWarmProofDriftHoldsBeforeMutation(t *testing.T) {
	for _, cause := range []string{"assignment", "duplicate", "reservation", "pool", "stamp", "revision", "principal", "owner", "uid", "rv", "finalizer", "mount", "device", "container", "pvc", "volume", "session", "service", "leader", "replacement"} {
		t.Run(cause, func(t *testing.T) {
			f, a := warmFixture(t, true)
			s := f.status(t, "")
			if !s.CanPark {
				t.Fatal(s)
			}
			p := a.pod
			switch cause {
			case "assignment":
				delete(p.Metadata.Labels, assignmentLabel)
			case "duplicate":
				a.duplicate = true
			case "reservation":
				p.Metadata.Labels[reservationLabel] = strings.Repeat("f", 32)
			case "pool":
				p.Metadata.Labels[poolLabel] = "other"
			case "stamp":
				delete(p.Metadata.Annotations, launchStamp)
			case "revision":
				p.Metadata.Annotations[poolRevision] = strings.Repeat("a", 64)
			case "principal":
				p.Metadata.Labels[principalLabel] = "other"
			case "owner":
				p.Metadata.Owners[0].UID = "other"
			case "uid":
				p.Metadata.UID = "other"
			case "rv":
				p.Metadata.ResourceVersion = "7"
			case "finalizer":
				p.Metadata.Finalizers = nil
			case "mount":
				p.Spec.Containers[0].VolumeMounts[0] = json.RawMessage(`{"name":"retained","mountPath":"/data","subPath":"other"}`)
			case "device":
				p.Spec.Containers[0].VolumeDevices = []json.RawMessage{wireJSON("raw")}
			case "container":
				p.Spec.Containers[0].Name = "foreign"
			case "pvc":
				a.claims["trees"].Metadata.UID = "other"
			case "volume":
				a.claims["data"].Spec.VolumeName = "other"
			case "session":
				if err := f.c.store.Retire(p.Metadata.Name, f.name); err != nil {
					t.Fatal(err)
				}
			case "service":
				f.c.writers.serviceUID = "other"
			case "leader":
				f.c.leader.(*parkingLeader).accept = false
			case "replacement":
				f.c.replacements.enqueue(replacementItem{Workspace: f.name})
			}
			f.rejectPark(t, s.Revision)
		})
	}
}

func temporaryClaim(p *leadership.WorkspacePod, name string) *leadership.VolumeClaim {
	claim := &leadership.VolumeClaim{Metadata: leadership.Metadata{Name: name, UID: "tmp-uid", Owners: []leadership.Owner{
		{APIVersion: "v1", Kind: "Pod", Name: p.Metadata.Name, UID: p.Metadata.UID, Controller: true},
	}}}
	claim.Spec.VolumeName = "temp-volume"
	claim.Status.Phase = "Bound"
	return claim
}

type denyTemporary struct {
	*parkingAPI
	denied string
	reads  int
}

func (a *denyTemporary) GetVolumeClaim(ctx context.Context, name string) (*leadership.VolumeClaim, error) {
	if name == a.denied {
		a.reads++
		return nil, errors.New("named retained claims only")
	}
	return a.parkingAPI.GetVolumeClaim(ctx, name)
}

func TestTemporaryReadDeniedBeforePark(t *testing.T) {
	pool := strings.Replace(parkingPool, `"emptyDir":{}`, `"ephemeral":{"volumeClaimTemplate":{"spec":{"accessModes":["ReadWriteOnce"]}}}`, 1)
	f := newManual(t, pool)
	f.launch(t)
	name := f.name + "-transient"
	f.api.claims[name] = temporaryClaim(f.api.pod, name)
	s := f.status(t, "")
	if !s.CanPark {
		t.Fatal(s)
	}
	denied := &denyTemporary{parkingAPI: f.api, denied: name}
	f.c.client = denied
	if now := f.status(t, ""); now.CanPark || now.HoldReason != "activity_unverified" {
		t.Fatal(now)
	}
	f.rejectPark(t, s.Revision)
	if denied.reads < 2 {
		t.Fatal("missing Apply recheck")
	}
	f.c.client = f.api
	f.api.claims[name].Metadata.Owners[0].UID = "other"
	f.rejectPark(t, s.Revision)
	delete(f.api.claims, name)
	f.rejectPark(t, s.Revision)
}

func TestLegacyHoldUntilIndependentLaunch(t *testing.T) {
	f := newManual(t, parkingPool)
	f.call.parkingTarget = false
	f.launch(t)
	old := f.api.pod
	delete(old.Metadata.Annotations, launchStamp)
	inode, err := f.c.store.SessionInode(f.name, f.name)
	if err != nil {
		t.Fatal(err)
	}
	f.call.parkingTarget = true
	f.launch(t)
	f.rejectPark(t, f.status(t, "").Revision)
	if f.api.deletes != 0 || f.api.creates != 1 {
		t.Fatal("fallback mutation")
	}

	// The writer independently retires. Only a later ordinary launch can
	// establish a fresh UID, with no activation by the parking endpoint.
	if err := f.api.DeleteWorkspace(t.Context(), old, true); err != nil {
		t.Fatal(err)
	}
	stoppedContainers(t, old)
	if err := f.c.writers.retireCandidate(t.Context(), old); err != nil || f.api.pod != nil {
		t.Fatal("ordinary retirement", err)
	}
	f.launch(t)
	if got, err := f.c.store.SessionInode(f.name, f.name); err != nil || got != inode ||
		f.api.pod.Metadata.UID == old.Metadata.UID || !f.status(t, "").CanPark {
		t.Fatal("retained session did not acquire launch proof")
	}
}

func TestLateBindingAndMissingParkedVolume(t *testing.T) {
	f := newManual(t, parkingPool)
	q := f.api.claims["trees"]
	q.Spec.VolumeName, q.Status.Phase = "", "Pending"
	f.launch(t)
	if f.status(t, "").CanPark {
		t.Fatal("unbound claim")
	}
	q.Spec.VolumeName, q.Status.Phase = "first", "Bound"
	s := f.status(t, "")
	if !s.CanPark {
		t.Fatal(s)
	}
	q.Spec.VolumeName = "second"
	f.rejectPark(t, s.Revision)
	q.Spec.VolumeName = "first"
	f.park(t)
	parked := f.status(t, "")
	r, n, err := f.c.parkingRecord(f.name)
	if err != nil {
		t.Fatal(err)
	}
	pin := r.Launch.Claims["trees"]
	pin.Volume = ""
	r.Launch.Claims["trees"] = pin
	if err := f.c.record(t.Context(), f.name, n, r); err != nil {
		t.Fatal(err)
	}
	op := parking.Operation{Action: "requeue", ID: "denied", ExpectedRevision: parked.Revision}
	if err := f.h.parking.Apply(t.Context(), "worker", f.name, op); err == nil || f.api.creates != 1 {
		t.Fatal("missing retained volume was inferred")
	}
}

func TestWarmRestoreHoldsOnUnselectedPhysicalWriter(t *testing.T) {
	f, a := warmFixture(t, true)
	old := a.pod
	f.park(t)
	s := f.status(t, "")
	// The old name appears again without the assignment selector.
	delete(old.Metadata.Labels, assignmentLabel)
	old.Metadata.UID = "reused"
	a.pod = old
	before, n := f.journal(t)
	if current := f.status(t, ""); current.CanRequeue || current.HoldReason != "retirement_unconfirmed" {
		t.Fatal(current)
	}
	op := parking.Operation{Action: "requeue", ID: "denied", ExpectedRevision: s.Revision}
	if err := f.h.parking.Apply(t.Context(), "worker", f.name, op); err == nil {
		t.Fatal("unobserved physical Pod")
	}
	if after, m := f.journal(t); n != m || !bytes.Equal(before, after) || a.creates != 1 || a.deletes != 1 {
		t.Fatal("attempted restore")
	}
}

func TestRunningPinsSurviveRepeatedPUT(t *testing.T) {
	f := newManual(t, parkingPool)
	f.launch(t)
	before, n := f.journal(t)
	s := f.status(t, "")
	f.api.claims["trees"].Spec.VolumeName = "other"
	f.launch(t)
	f.rejectPark(t, s.Revision)
	if after, m := f.journal(t); n != m || !bytes.Equal(before, after) || f.status(t, "").CanPark {
		t.Fatal("silently re-pinned a changed volume")
	}
}

func TestOnlyOneAcceptedParkAndResume(t *testing.T) {
	f, _ := warmFixture(t, true)
	f.c.writers.draining = func(key string) bool { return key == f.name }
	if _, err := f.h.parking.Lookup(t.Context(), "worker", f.name, ""); err == nil {
		t.Fatal("previous writer still draining")
	}
	f.c.writers.draining = nil
	for _, action := range []string{"park", "requeue"} {
		before := f.status(t, "")
		start := make(chan struct{})
		done := make(chan error, 2)
		ctx := t.Context()
		for _, id := range []string{"first", "second"} {
			go func() {
				<-start
				done <- f.h.parking.Apply(ctx, "worker", f.name, parking.Operation{ID: action + "-" + id, Action: action, ExpectedRevision: before.Revision})
			}()
		}
		close(start)
		a, b := <-done, <-done
		if (a == nil) == (b == nil) {
			t.Fatalf("expected one %s: %v, %v", action, a, b)
		}
		if action == "park" {
			f.retire(t, f.api.pod)
		}
		f.restart(t)
	}
	if f.api.deletes != 1 || f.api.creates != 2 || !f.status(t, "").CanPark {
		t.Fatal("duplicate operation")
	}
}

func TestCreateProofOutsideCanonicalRender(t *testing.T) {
	f := newManual(t, parkingPool)
	f.launch(t)
	check := func() {
		t.Helper()
		m, err := f.c.pools[f.call.Pool].build(f.name, f.call.Principal, f.call.Body, nil)
		if err != nil {
			t.Fatal(err)
		}
		uids := map[string]string{"trees": "uid-trees", "sessions": "uid-sessions", "data": "uid-data"}
		want := revision([]any{m.object, uids})
		record, _, err := f.c.parkingRecord(f.name)
		if err != nil || record.Launch.Shape != revision(m.object) || record.Launch.Stamp != want ||
			f.api.pod.Metadata.Annotations[launchStamp] != want {
			t.Fatal("wrong canonical render or launch digest")
		}
	}
	check()
	f.park(t)
	if r := f.apply(t, "requeue", "back", f.status(t, "")); r.State != "restoring" {
		t.Fatal(r)
	}
	check()
}
