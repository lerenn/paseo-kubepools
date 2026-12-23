package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
)

// Standalone inventory fixtures simulate two serialized first launches.
// Controller.Launch holds this lock through activation and journal commit.
func (w *warmPool) claim(ctx context.Context, call Request, pool controllerPool, workspace string, desired podManifest, credential string) (*leadership.WorkspacePod, string, string, error) {
	release, err := w.controller.poolLocks.acquire(ctx, executionKey(call.Principal, call.Pool))
	if err != nil {
		return nil, "", "", err
	}
	defer release()
	return w.claimLocked(ctx, call, pool, workspace, desired, credential, func(leadership.WorkspacePod) error { return nil })
}

type claimLookup struct {
	warmClient
	standbyErr, recheckErr error
	assigned               *leadership.WorkspacePod
	standbys               []leadership.WorkspacePod
	selectors              []string
}

func (l *claimLookup) ListWorkspacePods(_ context.Context, selector string) ([]leadership.WorkspacePod, error) {
	l.selectors = append(l.selectors, selector)
	switch len(l.selectors) {
	case 1:
		return nil, nil
	case 2:
		return l.standbys, l.standbyErr
	case 3:
		if l.assigned != nil {
			return []leadership.WorkspacePod{*l.assigned}, nil
		}
		return nil, l.recheckErr
	default:
		return nil, errors.New("unexpected additional Pod lookup")
	}
}

func TestWarmStandbyLookupFailureRechecksAssignment(t *testing.T) {
	const principal, pool, workspace = "person", "standard", "workspace"
	standbyError := errors.New("standby list unavailable")
	recheckError := errors.New("assignment recheck unavailable")
	owned := &leadership.WorkspacePod{}
	owned.Metadata.Name = "warm-pod"
	owned.Metadata.Owners = []leadership.Owner{{UID: "owner"}}
	owned.Metadata.Labels = map[string]string{
		managedLabel: managedBy, instanceLabel: "service", principalLabel: principal, assignmentLabel: workspace,
	}
	for _, tc := range []struct {
		name       string
		assignment *leadership.WorkspacePod
		err        error
		cold       string
	}{
		{name: "landed warm claim", assignment: owned},
		{name: "no claim; allow cold launch", cold: "the warm claim failed (standby list unavailable)"},
		{name: "recheck fails; refuse cold launch", err: recheckError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := &claimLookup{assigned: tc.assignment, standbyErr: standbyError, recheckErr: tc.err}
			controller := &Controller{writers: writerManager{serviceName: "service", serviceUID: "owner"}}
			standbys := &warmPool{client: lookup, controller: controller, inventory: make(map[string]*warmInventory)}
			standbys.set(&warmInventory{principal: principal, name: pool, until: time.Now().Add(time.Minute)})
			pod, cold, _, err := standbys.claim(context.Background(), Request{Principal: principal, Pool: pool}, controllerPool{}, workspace, podManifest{}, "")
			if !errors.Is(err, tc.err) || cold != tc.cold {
				t.Fatalf("claim = %+v, %q, %v; want %q and %v", pod, cold, err, tc.cold, tc.err)
			}
			if tc.assignment != nil && (pod == nil || pod.Metadata.Name != tc.assignment.Metadata.Name) || tc.assignment == nil && pod != nil {
				t.Fatalf("wrong assigned Pod: %+v", pod)
			}
			if len(lookup.selectors) != 3 ||
				!strings.Contains(lookup.selectors[0], assignmentLabel+"="+workspace) ||
				!strings.Contains(lookup.selectors[1], poolLabel+"="+pool) ||
				lookup.selectors[2] != lookup.selectors[0] {
				t.Fatalf("assignment was not rechecked after standby lookup failed: %v", lookup.selectors)
			}
		})
	}
}

type standbyLookup struct {
	warmClient
	pod    leadership.WorkspacePod
	claims int
}

func (l *standbyLookup) ListWorkspacePods(_ context.Context, selector string) ([]leadership.WorkspacePod, error) {
	if strings.Contains(selector, poolLabel+"=") {
		return []leadership.WorkspacePod{l.pod}, nil
	}
	return nil, nil
}

func (l *standbyLookup) ClaimWorkspace(_ context.Context, pod *leadership.WorkspacePod, labels, annotations map[string]string) (*leadership.WorkspacePod, error) {
	l.claims++
	for name, value := range labels {
		pod.Metadata.Labels[name] = value
	}
	for name, value := range annotations {
		pod.Metadata.Annotations[name] = value
	}
	return pod, nil
}

func TestWarmClaimRequiresReadyPodAndMatchingPublishedSubmoduleMounts(t *testing.T) {
	const principal, pool, workspace, id = "person", "standard", "workspace", "prepared"
	submodules := make([]string, 46)
	for i := range submodules {
		submodules[i] = fmt.Sprintf("module%02d:admin%02d", i, i)
	}
	withModules := strings.Join(submodules, ",")
	for _, tc := range []struct {
		name, actual, staged, want, cold, outcome string
		ready, claim                              bool
	}{
		{name: "ready 46 matches 46", actual: withModules, staged: withModules, want: withModules, ready: true, claim: true, outcome: "hit"},
		{name: "starting 46 matches 46", actual: withModules, staged: withModules, want: withModules, cold: "the matching warm pod is still starting", outcome: "empty"},
		{name: "ready zero cannot supply 46", staged: withModules, want: withModules, ready: true, cold: "the warm pod was built with other submodule mounts", outcome: "incompatible"},
		{name: "stale pod matching old launch is rejected", staged: withModules, ready: true, cold: "the warm pod was built with other submodule mounts", outcome: "incompatible"},
		{name: "ready fixture without submodules", ready: true, claim: true, outcome: "hit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := func(subs string) podManifest {
				return podManifest{annotations: map[string]string{
					worktreeAnnotation: "/worktree", repositoryAnnotation: "/repository/.git", gitLayoutAnnotation: "linked",
					gitAdminAnnotation: "worktrees/prepared", sshAnnotation: "", submodulesAnnotation: subs,
				}}
			}
			lookup := &standbyLookup{}
			lookup.pod.Metadata.Owners = []leadership.Owner{{UID: "owner"}}
			lookup.pod.Metadata.Labels = map[string]string{
				managedLabel: managedBy, instanceLabel: "service", principalLabel: principal, reservationLabel: id,
			}
			if tc.ready {
				if err := json.Unmarshal([]byte(`{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}`), &lookup.pod.Status); err != nil {
					t.Fatal(err)
				}
			}
			controller := &Controller{writers: writerManager{serviceName: "service", serviceUID: "owner"}}
			standbys := &warmPool{client: lookup, controller: controller, inventory: make(map[string]*warmInventory)}
			inventory := &warmInventory{principal: principal, name: pool, until: time.Now().Add(time.Minute),
				reservations: []reservation{{id: id, staged: manifest(tc.staged)}}}
			standbys.set(inventory)
			lookup.pod.Metadata.Annotations = manifest(tc.actual).annotations
			revision, _, _ := standbys.revision(inventory, "")
			lookup.pod.Metadata.Annotations[poolRevision] = revision
			identity := lifecycle.Identity{WorkspaceKey: lifecycle.WorkspaceKey(workspace), LaunchID: "8aa49f2f-5cd9-4c30-94c8-eebcb0228482"}
			pod, cold, outcome, err := standbys.claim(context.Background(), Request{Principal: principal, Pool: pool, Identity: identity},
				controllerPool{}, workspace, manifest(tc.want), "")
			if pod != nil {
				persisted, err := json.Marshal(pod)
				if err != nil {
					t.Fatal(err)
				}
				var loaded leadership.WorkspacePod
				if err := json.Unmarshal(persisted, &loaded); err != nil {
					t.Fatal(err)
				}
				if got := podIdentity(&loaded); got.WorkspaceKey != identity.WorkspaceKey || got.LaunchID != identity.LaunchID ||
					loaded.Metadata.Labels[assignmentLabel] != workspace {
					t.Fatalf("assignment metadata did not survive reloading: %+v", got)
				}
			}
			if err != nil || (pod != nil) != tc.claim || (lookup.claims == 1) != tc.claim || cold != tc.cold || outcome != tc.outcome {
				t.Fatalf("claim = (%v, %q, %q, %v), assignments = %d", pod != nil, cold, outcome, err, lookup.claims)
			}
		})
	}
}

func TestWarmMissSeparatesCapacityAndMountCompatibility(t *testing.T) {
	const principal, pool, workspace, reservationName = "person", "standard", "workspace", "reservation"
	desired := podManifest{annotations: map[string]string{
		worktreeAnnotation: "/worktrees/current", repositoryAnnotation: "/repo/.git",
		gitLayoutAnnotation: "linked", gitAdminAnnotation: "worktrees/current",
		sshAnnotation: "[]", submodulesAnnotation: "[]",
	}}
	for _, tc := range []struct {
		name      string
		standby   bool
		otherPath bool
		outcome   string
	}{
		{name: "empty", outcome: "empty"},
		{name: "different checkout", standby: true, otherPath: true, outcome: "empty"},
		{name: "same checkout with other mounts", standby: true, outcome: "incompatible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := &claimLookup{}
			if tc.standby {
				pod := leadership.WorkspacePod{}
				pod.Metadata.Owners = []leadership.Owner{{UID: "owner"}}
				pod.Metadata.Labels = map[string]string{
					managedLabel: managedBy, instanceLabel: "service", principalLabel: principal, reservationLabel: reservationName,
				}
				pod.Metadata.Annotations = map[string]string{}
				for key, value := range desired.annotations {
					pod.Metadata.Annotations[key] = value
				}
				pod.Metadata.Annotations[submodulesAnnotation] = "different"
				if tc.otherPath {
					pod.Metadata.Annotations[worktreeAnnotation] = "/worktrees/other"
				}
				lookup.standbys = []leadership.WorkspacePod{pod}
			}
			controller := &Controller{
				writers: writerManager{serviceName: "service", serviceUID: "owner"},
			}
			standbys := &warmPool{client: lookup, controller: controller, inventory: make(map[string]*warmInventory)}
			standbys.set(&warmInventory{principal: principal, name: pool, until: time.Now().Add(time.Minute),
				reservations: []reservation{{id: reservationName}}})
			_, _, outcome, err := standbys.claim(context.Background(), Request{Principal: principal, Pool: pool},
				controllerPool{}, workspace, desired, "")
			if err != nil || outcome != tc.outcome {
				t.Fatalf("outcome = %q, err = %v; want %q", outcome, err, tc.outcome)
			}
		})
	}
}

type rotationClient struct {
	pods      map[string]leadership.WorkspacePod
	created   int
	deleted   []string
	createErr error
}

func (f *rotationClient) ListWorkspacePods(_ context.Context, selector string) ([]leadership.WorkspacePod, error) {
	var pods []leadership.WorkspacePod
	for _, pod := range f.pods {
		if _, workspace, assignmentLookup := strings.Cut(selector, assignmentLabel+"="); assignmentLookup &&
			pod.Metadata.Labels[assignmentLabel] != workspace {
			continue
		}
		pods = append(pods, pod)
	}
	return pods, nil
}

func (f *rotationClient) ClaimWorkspace(_ context.Context, pod *leadership.WorkspacePod, labels, _ map[string]string) (*leadership.WorkspacePod, error) {
	current := f.pods[pod.Metadata.Name]
	if current.Metadata.DeletionTimestamp != nil || current.Metadata.Labels[assignmentLabel] != "" {
		return nil, leadership.ErrConflict
	}
	current.Metadata.Labels[assignmentLabel] = labels[assignmentLabel]
	f.pods[current.Metadata.Name] = current
	return &current, nil
}

func (f *rotationClient) DeleteWorkspace(_ context.Context, pod *leadership.WorkspacePod, compareVersion bool) error {
	current := f.pods[pod.Metadata.Name]
	if !compareVersion || current.Metadata.Labels[assignmentLabel] != "" {
		return leadership.ErrConflict
	}
	now := time.Now()
	current.Metadata.DeletionTimestamp = &now
	f.pods[current.Metadata.Name] = current
	f.deleted = append(f.deleted, current.Metadata.Name)
	return nil
}

func rotationManifest(name, _ string, request map[string]json.RawMessage, _ []mountMapping) (podManifest, error) {
	return podManifest{name: name, labels: map[string]string{}, annotations: map[string]string{
		worktreeAnnotation: string(request["root"]), repositoryAnnotation: "", gitLayoutAnnotation: "none", sshAnnotation: "", submodulesAnnotation: "",
	}}, nil
}

func rotationPod(manifest podManifest, id string, ready bool) leadership.WorkspacePod {
	var pod leadership.WorkspacePod
	pod.Metadata.Name = manifest.name
	pod.Metadata.Owners = []leadership.Owner{{UID: "owner"}}
	pod.Metadata.Annotations = manifest.annotations
	pod.Metadata.Labels = map[string]string{
		managedLabel: managedBy, instanceLabel: "service", principalLabel: "person", poolLabel: "standard", reservationLabel: id,
	}
	pod.Status.Phase = "Running"
	if ready {
		if err := json.Unmarshal([]byte(`{"conditions":[{"type":"Ready","status":"True"}]}`), &pod.Status); err != nil {
			panic(err)
		}
	}
	return pod
}

func rotationFixture(t *testing.T, target int, entries ...string) (*warmPool, *warmInventory, *rotationClient) {
	t.Helper()
	c := &Controller{
		writers:              writerManager{serviceName: "service", serviceUID: "owner"},
		releaseRevision:      strings.Repeat("b", 64),
		warmPreviousRevision: strings.Repeat("a", 64),
	}
	f := &rotationClient{pods: map[string]leadership.WorkspacePod{}}
	w := &warmPool{client: f, controller: c, inventory: map[string]*warmInventory{},
		report: func(*leadership.WorkspacePod, string, string) {},
		create: func(_ context.Context, manifest podManifest) (*leadership.WorkspacePod, error) {
			if f.createErr != nil {
				return nil, f.createErr
			}
			pod := rotationPod(manifest, manifest.labels[reservationLabel], false)
			f.pods[pod.Metadata.Name] = pod
			f.created++
			return &pod, nil
		},
	}
	current := &warmInventory{
		principal: "person", name: "standard", target: target, until: time.Now().Add(time.Minute),
		pool:      controllerPool{build: rotationManifest, warmCount: 8},
		discarded: map[string]warmProblem{}, replaced: map[string]warmProblem{}, retries: map[string]warmRetry{},
	}
	for _, id := range entries {
		request := map[string]json.RawMessage{"root": wireJSON("/checkouts/" + id)}
		staged, err := rotationManifest(id, current.principal, request, nil)
		if err != nil {
			t.Fatal(err)
		}
		current.reservations = append(current.reservations, reservation{id: id, request: request, staged: staged})
	}
	w.set(current)
	return w, current, f
}

func rotationSeed(w *warmPool, current *warmInventory, f *rotationClient, entry reservation, old bool, ready bool) {
	manifest, _ := rotationManifest(entry.id, current.principal, entry.request, nil)
	version := w.controller.releaseRevision
	if old {
		w.controller.releaseRevision = w.controller.warmPreviousRevision
		manifest.name += "-old"
	}
	revision, components, _ := w.revision(current, "")
	w.controller.releaseRevision = version
	manifest.annotations[poolRevision] = revision
	for key, value := range components {
		manifest.annotations[key] = value
	}
	f.pods[manifest.name] = rotationPod(manifest, entry.id, ready)
}

func rotationReconcile(t *testing.T, w *warmPool, current *warmInventory) map[string]string {
	t.Helper()
	states, err := w.reconcile(context.Background(), current)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func TestWarmRevisionSurgeBackoffAndClaimTakesPriority(t *testing.T) {
	w, current, f := rotationFixture(t, 2, "one", "two")
	for _, entry := range current.reservations {
		rotationSeed(w, current, f, entry, true, true)
	}
	f.createErr = errors.New("temporary scheduler failure")
	states := rotationReconcile(t, w, current)
	if states["one"] != "ready" || len(f.deleted) != 0 || current.discarded["one"].Reason != "pod-create-failed" {
		t.Fatalf("failed create: states %v, discarded %v, deletions %v", states, current.discarded, f.deleted)
	}
	f.createErr = nil
	rotationReconcile(t, w, current)
	if f.created != 0 {
		t.Fatal("retried before backoff elapsed")
	}
	clear(current.retries)
	rotationReconcile(t, w, current)
	rotationReconcile(t, w, current)
	if f.created != 2 || len(f.pods) != 4 || len(f.deleted) != 0 {
		t.Fatalf("target 2: created %d with %d pods and deletions %v", f.created, len(f.pods), f.deleted)
	}

	// A stale, non-Ready replacement survives a controller restart as a
	// Kubernetes pod, where its creation time still drives timeout handling.
	for name, pod := range f.pods {
		if pod.Metadata.Labels[reservationLabel] == "one" && name != "one-old" {
			then := time.Now().Add(-warmReadyTimeout - time.Minute)
			pod.Metadata.CreationTimestamp = &then
			f.pods[name] = pod
		}
	}
	states = rotationReconcile(t, w, current)
	if states["one"] != "ready" || len(f.deleted) != 1 || f.deleted[0] == "one-old" || current.discarded["one"].Reason != "readiness-timeout" {
		t.Fatalf("timeout: states %v, deletions %v, reasons %v", states, f.deleted, current.discarded)
	}

	// Two launches racing for the same checkout can consume only one of
	// its standbys, even when both runtime versions are Ready.
	for name, pod := range f.pods {
		if pod.Metadata.Labels[reservationLabel] == "two" && name != "two-old" {
			pod.Status = f.pods["two-old"].Status
			f.pods[name] = pod
		}
	}
	type result struct {
		pod *leadership.WorkspacePod
		err error
	}
	results := make(chan result, 2)
	for _, workspace := range []string{"a", "b"} {
		go func() {
			pod, _, _, err := w.claim(context.Background(), Request{Principal: "person", Pool: "standard"}, current.pool, workspace, current.reservations[1].staged, "")
			results <- result{pod, err}
		}()
	}
	claims := 0
	for range 2 {
		res := <-results
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.pod != nil {
			claims++
		}
	}
	if claims != 1 {
		t.Fatalf("wanted one assignment, got %d", claims)
	}
}

func TestWarmCheckoutHandoffWaitsForReadyAndAbsence(t *testing.T) {
	w, current, f := rotationFixture(t, 1, "old", "new")
	current.reservations[0].retireFor = "new"
	rotationSeed(w, current, f, current.reservations[0], false, true)
	states := rotationReconcile(t, w, current)
	if states["old"] != "ready" || states["new"] != "starting" || len(f.pods) != 2 || len(f.deleted) != 0 {
		t.Fatalf("unexpected preparation: states %v, deletions %v, pods %d", states, f.deleted, len(f.pods))
	}
	for name := range f.pods {
		if name != "old" {
			delete(f.pods, name)
		}
	}
	rotationSeed(w, current, f, current.reservations[1], false, true)
	for range 2 {
		states = rotationReconcile(t, w, current)
		if states["old"] != "retiring" || states["new"] != "ready" || len(f.deleted) != 1 {
			t.Fatalf("expected old pod to remain in retiring state: states %v, deletions %v", states, f.deleted)
		}
	}
	delete(f.pods, "old")
	states = rotationReconcile(t, w, current)
	if states["old"] != "retired" || len(f.pods) != 1 {
		t.Fatalf("wanted retirement ACK at target: states %v, pods %d", states, len(f.pods))
	}
	current.target = 0
	current.reservations = nil
	rotationReconcile(t, w, current)
	if f.created != 1 || len(f.deleted) != 2 {
		t.Fatalf("zero target did not drain without creating: created %d, deleted %v", f.created, f.deleted)
	}
}

func TestWarmUnsafeStandbyCannotBridgeRollout(t *testing.T) {
	for _, tc := range []struct {
		name, annotation, reason string
		missing                  bool
	}{
		{name: "unapproved revision", annotation: "paseo.dev/rev-shape", reason: "revision-mismatch"},
		{name: "revoked credentials", annotation: "paseo.dev/rev-credentials", reason: "revision-mismatch"},
		{name: "changed pool policy", annotation: "paseo.dev/rev-profile", reason: "revision-mismatch"},
		{name: "changed optional mount", annotation: "paseo.dev/rev-mounts", reason: "revision-mismatch"},
		{name: "changed checkout mount", annotation: submodulesAnnotation, reason: "checkout-mismatch"},
		{name: "missing reservation", missing: true, reason: "reservation-gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, current, f := rotationFixture(t, 1, "one")
			entry := current.reservations[0]
			rotationSeed(w, current, f, entry, true, true)
			if tc.missing {
				current.reservations = nil
			} else {
				f.pods["one-old"].Metadata.Annotations[tc.annotation] = "changed"
			}
			pod, _, _, err := w.claim(context.Background(), Request{Principal: "person", Pool: "standard"}, current.pool, "a", entry.staged, "")
			if err != nil || pod != nil {
				t.Fatalf("unsafe claim = %v, %v", pod, err)
			}
			var reason string
			w.report = func(_ *leadership.WorkspacePod, got, _ string) { reason = got }
			rotationReconcile(t, w, current)
			if reason != tc.reason || len(f.deleted) != 1 {
				t.Fatalf("deletions %v for %q, want %q", f.deleted, reason, tc.reason)
			}
		})
	}
}

func TestWarmClaimCanTakeLastCompatibleStandbyDuringRotation(t *testing.T) {
	w, current, f := rotationFixture(t, 1, "one")
	entry := current.reservations[0]
	rotationSeed(w, current, f, entry, true, true)
	rotationReconcile(t, w, current)
	call := Request{Principal: "person", Pool: "standard"}
	claimed, _, _, err := w.claim(context.Background(), call, current.pool, "first", entry.staged, "")
	if err != nil || claimed == nil || claimed.Metadata.Name != "one-old" {
		t.Fatalf("last Ready standby did not serve claim: %v, %v", claimed, err)
	}
	for name, pod := range f.pods {
		if name != "one-old" {
			pod.Status = claimed.Status
			f.pods[name] = pod
		}
	}
	duplicate, _, _, err := w.claim(context.Background(), call, current.pool, "second", entry.staged, "")
	if err != nil || duplicate != nil {
		t.Fatalf("replacement must not reuse the assigned checkout: %v, %v", duplicate, err)
	}
	states := rotationReconcile(t, w, current)
	if states["one"] != "assigned" || len(f.deleted) != 1 || f.deleted[0] == "one-old" {
		t.Fatalf("wrong post-claim reconciliation: states %v, deletions %v", states, f.deleted)
	}
}

func TestWarmReconcilePreservesReadyPodDuringClaim(t *testing.T) {
	w, current, f := rotationFixture(t, 1, "one")
	entry := current.reservations[0]
	rotationSeed(w, current, f, entry, false, true)
	standby := f.pods["one"]
	standby.Metadata.UID = "ready-pod-uid"
	f.pods["one"] = standby
	if states := rotationReconcile(t, w, current); states["one"] != "ready" {
		t.Fatalf("standby was not Ready: %v", states)
	}

	// The plugin has started verifying the checkout, but assignment has not
	// happened yet. Its next inventory must still name this reservation.
	current.reservations[0].claimed = true
	if states := rotationReconcile(t, w, current); states["one"] != "ready" || len(f.deleted) != 0 || f.created != 0 {
		t.Fatalf("in-flight claim disturbed standby: states %v, deleted %v, created %d", states, f.deleted, f.created)
	}
	call := Request{Principal: "person", Pool: "standard"}
	claimed, _, _, err := w.claim(context.Background(), call, current.pool, "workspace", entry.staged, "")
	if err != nil || claimed == nil || claimed.Metadata.UID != standby.Metadata.UID {
		t.Fatalf("claim did not reuse Ready pod %q: %v, %v", standby.Metadata.UID, claimed, err)
	}

	current.reservations = nil
	rotationReconcile(t, w, current)
	if len(f.deleted) != 0 {
		t.Fatalf("omitting completed claim deleted its assigned pod: %v", f.deleted)
	}
}

func TestWarmReconcileRemovesUnassignedPodWhenClaimHoldEnds(t *testing.T) {
	w, current, f := rotationFixture(t, 1, "one")
	current.reservations[0].claimed = true
	rotationSeed(w, current, f, current.reservations[0], false, true)
	rotationReconcile(t, w, current)
	if len(f.deleted) != 0 {
		t.Fatalf("in-flight standbys were discarded: %v", f.deleted)
	}

	var reason string
	w.report = func(_ *leadership.WorkspacePod, got, _ string) { reason = got }
	current.reservations = nil
	rotationReconcile(t, w, current)
	if len(f.deleted) != 1 || f.deleted[0] != "one" || reason != "reservation-gone" {
		t.Fatalf("abandoned standby cleanup: deleted %v, reason %q", f.deleted, reason)
	}
}

func TestWarmInventoryRefreshDelayDoesNotRecreateStandby(t *testing.T) {
	w, current, f := rotationFixture(t, 1, "one")
	entry := current.reservations[0]
	rotationSeed(w, current, f, entry, false, true)
	current.until = time.Now().Add(-time.Second)
	rotationReconcile(t, w, current)
	call := Request{Principal: current.principal, Pool: current.name}
	pod, _, outcome, err := w.claim(context.Background(), call, current.pool, "workspace", entry.staged, "")
	if err != nil || pod != nil || outcome != "unavailable" || len(f.deleted) != 0 || f.created != 0 {
		t.Fatalf("expired inventory changed or assigned its standby: outcome %q, pod %v, error %v, deleted %v, created %d", outcome, pod, err, f.deleted, f.created)
	}
	current.until = time.Now().Add(inventoryTTL)
	if states := rotationReconcile(t, w, current); states["one"] != "ready" || len(f.deleted) != 0 || f.created != 0 {
		t.Fatalf("refresh did not reuse standby: states %v, deleted %v, created %d", states, f.deleted, f.created)
	}
	current.until = time.Now().Add(-inventoryCleanupGrace - time.Second)
	rotationReconcile(t, w, current)
	if len(f.deleted) != 1 || f.deleted[0] != "one" {
		t.Fatalf("expired standby was not cleaned up: %v", f.deleted)
	}
}
