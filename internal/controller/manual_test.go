package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

type parkingLeader struct{ stubLeader }

func (l *parkingLeader) EnterMutation(context.Context) (func(), bool) {
	return func() {}, l.Accepting()
}

func (*parkingLeader) WorkspaceDraining(string) bool { return false }
func (*parkingLeader) ExecStarted(string) func()     { return func() {} }

type parkingAPI struct {
	*leadership.KubeClient
	pod              *leadership.WorkspacePod
	claims           map[string]*leadership.VolumeClaim
	creates, deletes int
	reject, pending  bool
}

func (a *parkingAPI) GetWorkspace(_ context.Context, name string) (*leadership.WorkspacePod, error) {
	if a.pod != nil && a.pod.Metadata.Name != name {
		return nil, nil
	}
	return a.pod, nil
}
func (a *parkingAPI) ListWorkspacePods(context.Context, string) ([]leadership.WorkspacePod, error) {
	return nil, nil
}
func (a *parkingAPI) GetVolumeClaim(_ context.Context, name string) (*leadership.VolumeClaim, error) {
	return a.claims[name], nil
}
func (a *parkingAPI) CreateWorkspace(_ context.Context, obj any) (*leadership.WorkspacePod, error) {
	a.creates++
	if a.reject {
		return nil, &leadership.APIError{Status: 422}
	}
	if a.pod != nil {
		return nil, leadership.ErrConflict
	}
	var p leadership.WorkspacePod
	if err := json.Unmarshal(wireJSON(obj), &p); err != nil {
		return nil, err
	}
	p.Metadata.UID = fmt.Sprintf("writer-%d", a.creates)
	p.Metadata.ResourceVersion = "5"
	p.Spec.NodeName = "node"
	if err := json.Unmarshal([]byte(`{"Phase":"Running","Conditions":[{"type":"Ready","status":"True"}]}`), &p.Status); err != nil {
		return nil, err
	}
	if a.pending {
		p.Status.Phase = "Pending"
		p.Status.Conditions[0].Status = "False"
	}
	a.pod = &p
	return &p, nil
}
func (a *parkingAPI) DeleteWorkspace(_ context.Context, p *leadership.WorkspacePod, rv bool) error {
	if !rv || p.Metadata.UID != a.pod.Metadata.UID || p.Metadata.ResourceVersion != a.pod.Metadata.ResourceVersion {
		return leadership.ErrConflict
	}
	now := time.Now()
	a.pod.Metadata.DeletionTimestamp = &now
	a.deletes++
	return nil
}
func (a *parkingAPI) RemoveWorkspaceFinalizer(_ context.Context, p *leadership.WorkspacePod, f string) error {
	if f != sessionstorage.Finalizer || a.pod != p {
		return errors.New("incorrect retirement")
	}
	a.pod = nil
	return nil
}

const parkingPool = `{
 "image":"sandbox:test","warmPoolCount":1,
 "worktree":{"claimName":"trees","basePath":"/workspace","subPath":"projects","pathDepth":1},
 "container":{"securityContext":{"runAsUser":1000,"runAsGroup":1000},
 "volumeMounts":[{"name":"retained","mountPath":"/data","subPath":"account"},{"name":"transient","mountPath":"/data/scratch"}]},
 "podSpec":{"volumes":[{"name":"retained","persistentVolumeClaim":{"claimName":"data"}},{"name":"transient","emptyDir":{}}]},
 "sessionPersistence":{"claimName":"sessions","gid":1000,"harnesses":{"claude":{"configDir":"/home/paseo/.claude"},"codex":{"configDir":"/home/paseo/.codex"}}},
 "mcpRelay":{"upstreamURL":"https://relay.example.test/mcp/agents","caSecretName":"relay-ca","image":"relay:test"}
}`

type manualFixture struct {
	c          *Controller
	api        *parkingAPI
	call       Request
	name, root string
	h          *Handler
}

func newManual(t *testing.T, pool string) *manualFixture {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, os.ModeSetgid|0700); err != nil {
		t.Fatal(err)
	}
	s, err := sessionstorage.Open(root, uint32(os.Getuid()), uint32(os.Getgid()), sessionstorage.SyncDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Initialize(); err != nil {
		t.Fatal(err)
	}
	owner := leadership.Metadata{Name: "controller", UID: "service"}
	pools, _, err := loadPools(map[string]json.RawMessage{"tools": json.RawMessage(pool)}, owner, "")
	if err != nil {
		t.Fatal(err)
	}
	api := &parkingAPI{claims: map[string]*leadership.VolumeClaim{}}
	for _, claim := range []string{"trees", "sessions", "data"} {
		q := &leadership.VolumeClaim{Metadata: leadership.Metadata{Name: claim, UID: "uid-" + claim, ResourceVersion: "1"}}
		q.Spec.VolumeName = "volume-" + claim
		q.Status.Phase = "Bound"
		api.claims[claim] = q
	}
	leader := &parkingLeader{stubLeader{accept: true}}
	c := &Controller{client: api, store: s, pools: pools, leader: leader, principals: map[string]Principal{"worker": {Pools: []string{"tools"}, GatewayIdentity: "client.example.test"}}, activity: map[string]activityEntry{}, replacements: newReplacementQueue(s), crashes: newCrashTracker(time.Now)}
	c.writers = writerManager{serviceName: owner.Name, serviceUID: owner.UID, client: api, slots: s, locks: &c.locks}
	c.warm = &warmPool{client: api, controller: c}
	h, err := New(c.principals, false, leader, c)
	if err != nil {
		t.Fatal(err)
	}
	h, err = configureManual(h, c)
	if err != nil {
		t.Fatal(err)
	}
	call := Request{parkingTarget: true, Principal: "worker", Pool: "tools", Workspace: "gw-" + strings.Repeat("b", 64), Body: map[string]json.RawMessage{"root": wireJSON("/workspace/demo"), "git": wireJSON(map[string]string{"layout": "none"})}}
	return &manualFixture{c, api, call, c.workspaceName(call), root, h}
}

func (f *manualFixture) status(t *testing.T, id string) parking.Snapshot {
	t.Helper()
	s, err := f.h.parking.Lookup(t.Context(), "worker", f.name, id)
	if err != nil || !s.Matches("worker", f.name, id) {
		t.Fatalf("invalid observation %#v %v", s, err)
	}
	return s
}
func (f *manualFixture) apply(t *testing.T, action, id string, s parking.Snapshot) parking.Result {
	t.Helper()
	return f.h.parkingResult(t.Context(), "worker", "tools", action, parking.Request{WorkspaceID: f.call.Workspace, OperationID: id, ExpectedRevision: s.Revision}, false)
}

func (f *manualFixture) park(t *testing.T) {
	t.Helper()
	p := f.api.pod
	s := f.status(t, "")
	if !s.CanPark {
		t.Fatalf("ineligible %#v", s)
	}
	if r := f.apply(t, "park", "pause", s); r.State != "parking" || f.api.deletes != 1 {
		t.Fatalf("parking %#v", r)
	}
	if _, err := f.c.Status(t.Context(), f.call); err == nil {
		t.Fatal("route change allowed")
	}
	if _, err := f.c.Launch(t.Context(), f.call); err == nil {
		t.Fatal("automatic restart")
	}
	f.retire(t, p)
}
func (f *manualFixture) retire(t *testing.T, p *leadership.WorkspacePod) {
	t.Helper()
	f.terminate(t, p)
	if !f.status(t, "").CanRequeue {
		t.Fatal("no durable park")
	}
}

func (f *manualFixture) terminate(t *testing.T, p *leadership.WorkspacePod) {
	t.Helper()
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || f.api.pod == nil {
		t.Fatal("premature retirement")
	}
	if f.status(t, "").CanRequeue {
		t.Fatal("second writer permitted")
	}
	stoppedContainers(t, p)
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || f.api.pod != nil {
		t.Fatalf("retirement %v", err)
	}
}

func TestParkingAvailabilityRequiresAnUnboundSession(t *testing.T) {
	f := newManual(t, parkingPool)
	q := parking.Request{WorkspaceID: f.call.Workspace}
	check := func(want string) {
		t.Helper()
		if got := f.h.parkingResult(t.Context(), "worker", "tools", "status", q, true); got != q.Held(want) {
			t.Fatalf("expected %s, got %#v", want, got)
		}
	}
	check("authority_unavailable")
	if _, err := f.c.Launch(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	p := f.api.pod
	f.api.pod = nil
	check("authority_unavailable") // disappeared without releasing the binding
	f.api.pod = p
	if err := f.api.DeleteWorkspace(t.Context(), p, true); err != nil {
		t.Fatal(err)
	}
	stoppedContainers(t, p)
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	check("no_active_instance")
	f.c.writers.draining = func(string) bool { return true }
	check("authority_unavailable")
	f.c.writers.draining = nil
	f.c.touch(f.name, 1)
	check("authority_unavailable")
	f.c.touch(f.name, -1)
	// No Job list grant. Check exact journal pins and the complete Pod list.
	j := &jobFixture{parkingAPI: f.api, t: t}
	f.c.jobs, f.c.client = j, j
	r := parkingRecord{State: "running", Launch: coldLaunch{Sandbox: f.name, Principal: "worker", Pool: "tools",
		ServiceUID: "service", PodUID: p.Metadata.UID}, Jobs: []jobPin{{Pod: f.name, ParentUID: p.Metadata.UID, Label: "parent", Name: "task"}}}
	_, seq, err := f.c.parkingRecord(f.name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.c.record(t.Context(), f.name, seq, r); err != nil {
		t.Fatal(err)
	}
	check("authority_unavailable")
	r.Jobs[0].UID = "task-uid"
	if err := f.c.record(t.Context(), f.name, seq+1, r); err != nil {
		t.Fatal(err)
	}
	j.job = &leadership.TemporaryJob{Metadata: leadership.Metadata{Name: "task"}}
	check("authority_unavailable")
	j.job = nil
	j.failList = true
	check("authority_unavailable")
	j.failList = false
	check("no_active_instance")
	if j.inventories == 0 || j.creates != 0 || j.removes != 0 {
		t.Fatal("expected only passive evidence")
	}
}

func TestManualStorageCycle(t *testing.T) {
	for _, name := range []string{"transient", "arbitrary-name"} {
		t.Run(name, func(t *testing.T) {
			f := newManual(t, strings.ReplaceAll(parkingPool, "transient", name))
			if _, err := f.c.Launch(t.Context(), f.call); err != nil {
				t.Fatal(err)
			}
			before := f.api.pod
			file := filepath.Join(f.root, "slots", f.name, f.name, "codex", "sessions", "note")
			if err := os.WriteFile(file, []byte("retained"), 0600); err != nil {
				t.Fatal(err)
			}
			f.c.touch(f.name, 1)
			if held := f.status(t, ""); held.CanPark || held.HoldReason != "activity_unverified" {
				t.Fatalf("open execution stream must block parking: %#v", held)
			}
			f.c.touch(f.name, -1)
			f.park(t)
			if _, err := f.c.Launch(t.Context(), f.call); err == nil {
				t.Fatal("parked launch")
			}
			if r := f.apply(t, "requeue", "return", f.status(t, "")); r.State != "restoring" || r.CanPark || r.CanRequeue || f.status(t, "return").State != "running" {
				t.Fatalf("return %#v", r)
			}
			data, err := os.ReadFile(file)
			if err != nil || string(data) != "retained" {
				t.Fatal("session lost")
			}
			if f.api.pod.Metadata.UID == before.Metadata.UID || f.api.pod.Metadata.Name != before.Metadata.Name || f.api.creates != 2 || f.api.deletes != 1 {
				t.Fatal("unexpected physical lifecycle")
			}
			if f.status(t, "pause").State != "parked" || !f.status(t, "").CanPark {
				t.Fatal("missing history or next cycle")
			}
			if err := f.h.parking.Apply(t.Context(), "worker", f.name, parking.Operation{Action: "park", ID: "pause", ExpectedRevision: f.status(t, "").Revision}); err == nil {
				t.Fatal("operation replay")
			}
			for _, p := range []*leadership.WorkspacePod{before, f.api.pod} {
				kinds := map[string]string{}
				for _, raw := range p.Spec.Volumes {
					v, e := classify(raw)
					if e != nil {
						t.Fatal(e)
					}
					kinds[v.Name] = v.Kind
				}
				if kinds["retained"] != "persistentVolumeClaim" || kinds[name] != "emptyDir" {
					t.Fatalf("storage %v", kinds)
				}
			}
		})
	}
}

func TestManualRestoreRefusals(t *testing.T) {
	for _, cause := range []string{"changed-claim", "changed-volume", "create", "canceled"} {
		t.Run(cause, func(t *testing.T) {
			f := newManual(t, parkingPool)
			if _, err := f.c.Launch(t.Context(), f.call); err != nil {
				t.Fatal(err)
			}
			f.park(t)
			s := f.status(t, "")
			ctx := t.Context()
			switch cause {
			case "changed-claim":
				f.api.claims["data"].Metadata.UID = "replacement"
			case "changed-volume":
				f.api.claims["trees"].Spec.VolumeName = "replacement"
			case "create":
				f.api.reject = true
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			op := parking.Operation{Action: "requeue", ID: "return", ExpectedRevision: s.Revision}
			if err := f.h.parking.Apply(ctx, "worker", f.name, op); err == nil {
				t.Fatal("unexpected acceptance")
			}
			if _, err := f.c.store.SessionInode(f.name, ""); err != nil || f.api.pod != nil || f.api.deletes != 1 {
				t.Fatal("unsafe cleanup")
			}
			if cause == "create" {
				if f.status(t, "return").State != "restoring" || f.api.creates != 2 {
					t.Fatal("lost create attempt")
				}
				if err := f.h.parking.Apply(ctx, "worker", f.name, op); err == nil || f.api.creates != 2 {
					t.Fatal("replayed create")
				}
			} else if f.api.creates != 1 {
				t.Fatal("unapproved create")
			}
		})
	}
}
func (*parkingAPI) CreateEvent(context.Context, *leadership.WorkspacePod, string, string, string, string) error {
	return nil
}
