package leadership

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

type fakeClient struct {
	lease    *Lease
	pods     map[string]*Pod
	sets     map[string]*ReplicaSet
	revision int
}

func (f *fakeClient) Lease(context.Context, string) (*Lease, error) {
	if f.lease == nil {
		return nil, nil
	}
	return copiedLease(f.lease, f.lease.Metadata.Name), nil
}
func (f *fakeClient) WriteLease(_ context.Context, lease *Lease, create bool) (*Lease, error) {
	if create != (f.lease == nil) || (!create && lease.Metadata.ResourceVersion != f.lease.Metadata.ResourceVersion) {
		return nil, ErrConflict
	}
	f.revision++
	next := copiedLease(lease, lease.Metadata.Name)
	next.Metadata.ResourceVersion = strconv.Itoa(f.revision)
	f.lease = next
	return copiedLease(next, next.Metadata.Name), nil
}
func (f *fakeClient) Pod(_ context.Context, name string) (*Pod, error) { return f.pods[name], nil }
func (f *fakeClient) ReplicaSet(_ context.Context, name string) (*ReplicaSet, error) {
	return f.sets[name], nil
}

func TestHandoffWaitsForMutationAndConfirmsNewHolder(t *testing.T) {
	client := &fakeClient{pods: make(map[string]*Pod), sets: make(map[string]*ReplicaSet)}
	stamp := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	for index, name := range []string{"old", "new"} {
		set := &ReplicaSet{Metadata: Metadata{Name: "set-" + name, UID: "rs-" + name,
			Owners:      []Owner{{Name: "pool-deployment", UID: "deployment", Kind: "Deployment", Controller: true}},
			Annotations: map[string]string{revisionAnnotation: strconv.Itoa(index + 1)}}}
		client.sets[set.Metadata.Name] = set
		var pod Pod
		if err := json.Unmarshal([]byte(`{"status":{"containerStatuses":[{"restartCount":0,"state":{"running":{}}}]}}`), &pod); err != nil {
			t.Fatal(err)
		}
		pod.Metadata = Metadata{Name: name, UID: "uid-" + name,
			Owners: []Owner{{Name: set.Metadata.Name, UID: set.Metadata.UID, Kind: "ReplicaSet", Controller: true}}}
		client.pods[name] = &pod
	}
	var oldPreparations, newPreparations int
	create := func(name string, count *int) *Runtime {
		t.Helper()
		runtime, err := New(Config{Client: client, LeaseName: "gateway", DeploymentName: "pool-deployment", PodName: name, PodUID: "uid-" + name,
			PrepareToLead: func() error { *count++; return nil }, Now: func() time.Time { return stamp }})
		if err != nil {
			t.Fatal(err)
		}
		return runtime
	}
	old, next := create("old", &oldPreparations), create("new", &newPreparations)
	ctx := context.Background()
	tick := func(r *Runtime) {
		t.Helper()
		if done, err := r.step(ctx); done || err != nil {
			t.Fatalf("step %q = %v, %v", r.PodName, done, err)
		}
	}
	tick(old)
	if !old.Accepting() || oldPreparations != 1 || client.lease.Spec.Transitions != 1 {
		t.Fatalf("initial ownership not established: %+v", client.lease)
	}
	release, ok := old.EnterMutation(ctx)
	if !ok {
		t.Fatal("initial owner refused mutation")
	}

	tick(next)
	if client.lease.Metadata.Annotations[candidateAnnotation] == "" || next.Accepting() {
		t.Fatal("replacement failed to propose handoff")
	}
	tick(old)
	if old.Accepting() || client.lease.Spec.Holder != old.PodUID {
		t.Fatal("initial owner accepted more work or released during mutation")
	}
	if _, ok := old.EnterMutation(ctx); ok {
		t.Fatal("old holder admitted a new mutation")
	}

	release()
	tick(old)
	if client.lease.Spec.Holder != "" || old.Accepting() {
		t.Fatal("old holder did not release promptly")
	}
	tick(next)
	if !next.Accepting() || client.lease.Spec.Holder != next.PodUID || client.lease.Spec.Transitions != 2 || newPreparations != 1 {
		t.Fatal("replacement did not obtain a new fenced epoch")
	}
	tick(old)
	if old.Accepting() {
		t.Fatal("old holder reclaimed Lease")
	}

	client.lease.Spec.Transitions++
	if _, ok := next.EnterMutation(ctx); ok || next.Accepting() {
		t.Fatal("accepted a mutation against a stale epoch")
	}
}

func TestExpiredLeaseRemainsOwnedWhileHolderPodExists(t *testing.T) {
	stamp := time.Now()
	lease := copiedLease(nil, "gateway")
	lease.Spec.Holder, lease.Spec.Renewed, lease.Spec.DurationSeconds = "uid-old", microTime(stamp.Add(-time.Hour)), 15
	lease.Metadata.Annotations[holderAnnotation] = "old"
	client := &fakeClient{lease: lease, pods: map[string]*Pod{"old": {Metadata: Metadata{UID: "uid-old"}}}}
	r, err := New(Config{Client: client, LeaseName: "gateway", PodName: "next", PodUID: "uid-next"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.canAcquire(context.Background(), lease, stamp); ok || err != nil {
		t.Fatalf("took over from an expired but existing holder: %v, %v", ok, err)
	}
	delete(client.pods, "old")
	if ok, err := r.canAcquire(context.Background(), lease, stamp); !ok || err != nil {
		t.Fatalf("refused takeover after holder disappeared: %v, %v", ok, err)
	}
}
