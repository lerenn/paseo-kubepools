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

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/sessionstorage"
)

type parkingLeader struct{ stubLeader }

func (*parkingLeader) WorkspaceDraining(string) bool { return false }
func (*parkingLeader) ExecStarted(string) func()     { return func() {} }

type parkingAPI struct {
	*leadership.KubeClient
	pod                          *leadership.SandboxPod
	claims                       map[string]*leadership.DockerStateClaim
	creates, deletes, provisions int
	reject                       bool
}

func (a *parkingAPI) GetSandbox(context.Context, string) (*leadership.SandboxPod, error) {
	return a.pod, nil
}
func (a *parkingAPI) ListSandboxPods(context.Context, string) ([]leadership.SandboxPod, error) {
	return nil, nil
}
func (a *parkingAPI) GetDockerStateClaim(_ context.Context, name string) (*leadership.DockerStateClaim, error) {
	return a.claims[name], nil
}
func (a *parkingAPI) CreateDockerStateClaim(_ context.Context, q *leadership.DockerStateClaim) error {
	a.provisions++
	if a.claims[q.Metadata.Name] != nil {
		return leadership.ErrConflict
	}
	q.Metadata.UID = "engine"
	q.Metadata.ResourceVersion = "1"
	q.Spec.VolumeName = "disk"
	q.Status.Phase = "Bound"
	a.claims[q.Metadata.Name] = q
	return nil
}
func (a *parkingAPI) CreateSandbox(_ context.Context, obj any) (*leadership.SandboxPod, error) {
	a.creates++
	if a.reject {
		return nil, &leadership.APIError{Status: 422}
	}
	if a.pod != nil {
		return nil, leadership.ErrConflict
	}
	var p leadership.SandboxPod
	if err := json.Unmarshal(wireJSON(obj), &p); err != nil {
		return nil, err
	}
	p.Metadata.UID = fmt.Sprintf("writer-%d", a.creates)
	p.Metadata.ResourceVersion = "5"
	p.Spec.NodeName = "node"
	if err := json.Unmarshal([]byte(`{"Phase":"Running","Conditions":[{"type":"Ready","status":"True"}]}`), &p.Status); err != nil {
		return nil, err
	}
	a.pod = &p
	return &p, nil
}
func (a *parkingAPI) DeleteSandbox(_ context.Context, p *leadership.SandboxPod, rv bool) error {
	if !rv || p.Metadata.UID != a.pod.Metadata.UID || p.Metadata.ResourceVersion != a.pod.Metadata.ResourceVersion {
		return leadership.ErrConflict
	}
	now := time.Now()
	a.pod.Metadata.DeletionTimestamp = &now
	a.deletes++
	return nil
}
func (a *parkingAPI) RemoveSandboxFinalizer(_ context.Context, p *leadership.SandboxPod, f string) error {
	if f != sessionstorage.Finalizer || a.pod != p {
		return errors.New("incorrect retirement")
	}
	a.pod = nil
	return nil
}

const parkingProfile = `{
 "image":"sandbox:test","warmPoolCount":1,
 "worktree":{"claimName":"trees","basePath":"/workspace","subPath":"projects","pathDepth":1},
 "container":{"securityContext":{"runAsUser":1000,"runAsGroup":1000},
 "volumeMounts":[{"name":"retained","mountPath":"/data","subPath":"account"},{"name":"transient","mountPath":"/data/scratch"}]},
 "podSpec":{"volumes":[{"name":"retained","persistentVolumeClaim":{"claimName":"data"}},{"name":"transient","emptyDir":{}}]},
 "sessionPersistence":{"claimName":"sessions","gid":1000,"harnesses":{"claude":{"configDir":"/home/paseo/.claude"},"codex":{"configDir":"/home/paseo/.codex"}}},
 "mcpRelay":{"upstreamURL":"https://relay.example.test/mcp/agents","caSecretName":"relay-ca","image":"relay:test"},
 "docker":{"enabled":true,"image":"engine:test","socketGroup":1000,"sizeLimit":"2Gi","resources":{"requests":{"ephemeral-storage":"2Gi"}}}
}`

type manualFixture struct {
	c          *Controller
	api        *parkingAPI
	call       Request
	name, root string
	h          *Handler
}

func newManual(t *testing.T, persistent bool, profile string) *manualFixture {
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
	owner := leadership.Metadata{Name: "controller", UID: "service", Namespace: "example"}
	profiles, _, err := loadProfiles(map[string]json.RawMessage{"tools": json.RawMessage(profile)}, owner, "")
	if err != nil {
		t.Fatal(err)
	}
	api := &parkingAPI{claims: map[string]*leadership.DockerStateClaim{}}
	for _, claim := range []string{"trees", "sessions", "data"} {
		q := &leadership.DockerStateClaim{Metadata: leadership.Metadata{Name: claim, UID: "uid-" + claim, ResourceVersion: "1"}}
		q.Spec.VolumeName = "volume-" + claim
		q.Status.Phase = "Bound"
		api.claims[claim] = q
	}
	leader := &parkingLeader{stubLeader{accept: true}}
	c := &Controller{client: api, store: s, profiles: profiles, leader: leader, principals: map[string]Principal{"worker": {Profiles: []string{"tools"}, GatewayIdentity: "gateway.example.test"}}, activity: map[string]activityEntry{}, replacements: newReplacementQueue(s), crashes: newCrashTracker(time.Now), dockerState: dockerStorage{owner: owner.UID, client: api, fleet: persistent, class: "fast", size: "2Gi", scratch: "512Mi"}}
	c.writers = writerManager{serviceName: owner.Name, serviceUID: owner.UID, client: api, slots: s, locks: &c.locks}
	c.warm = &warmPool{client: api, controller: c}
	h, err := New(c.principals, false, leader, c)
	if err != nil {
		t.Fatal(err)
	}
	h, err = configureManual(h, c, "local", "", "")
	if err != nil {
		t.Fatal(err)
	}
	call := Request{Principal: "worker", Profile: "tools", Workspace: "gw-" + strings.Repeat("b", 64), Body: map[string]json.RawMessage{"root": wireJSON("/workspace/demo"), "git": wireJSON(map[string]string{"layout": "none"})}}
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
	return f.h.parkingResult(t.Context(), "worker", "tools", action, parking.Request{WorkspaceID: f.call.Workspace, OperationID: id, ExpectedRevision: s.Revision})
}

func (f *manualFixture) park(t *testing.T) {
	t.Helper()
	p := f.api.pod
	s := f.status(t, "")
	if !s.CanPark {
		_, ok := f.c.fresh.Load(f.name)
		t.Fatalf("ineligible (fresh %v) %#v", ok, s)
	}
	if r := f.apply(t, "park", "pause", s); r.State != "parking" || f.api.deletes != 1 {
		t.Fatalf("parking %#v", r)
	}
	if _, err := f.c.Launch(t.Context(), f.call); err == nil {
		t.Fatal("automatic restart")
	}
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || f.api.pod == nil {
		t.Fatal("premature retirement")
	}
	if f.status(t, "").CanRequeue {
		t.Fatal("second writer permitted")
	}
	for _, container := range p.Spec.Containers {
		var cs leadership.ContainerStatus
		if err := json.Unmarshal([]byte(`{"state":{"terminated":{"containerID":"finished"}}}`), &cs); err != nil {
			t.Fatal(err)
		}
		cs.Name = container.Name
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, cs)
	}
	if err := f.c.writers.retireCandidate(t.Context(), p); err != nil || f.api.pod != nil {
		t.Fatalf("retirement %v", err)
	}
	if !f.status(t, "").CanRequeue {
		t.Fatal("no durable park")
	}
}

func TestManualStorageCycle(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(fmt.Sprintf("persistent=%v", persistent), func(t *testing.T) {
			f := newManual(t, persistent, parkingProfile)
			if _, err := f.c.Launch(t.Context(), f.call); err != nil {
				t.Fatal(err)
			}
			before := f.api.pod
			file := filepath.Join(f.root, "slots", f.name, f.name, "codex", "sessions", "note")
			if err := os.WriteFile(file, []byte("retained"), 0600); err != nil {
				t.Fatal(err)
			}
			f.c.touch(f.name, 1)
			if f.status(t, "").CanPark {
				t.Fatal("busy")
			}
			f.c.touch(f.name, -1)
			f.park(t)
			if _, err := f.c.Launch(t.Context(), f.call); err == nil {
				t.Fatal("parked launch")
			}
			if r := f.apply(t, "requeue", "return", f.status(t, "")); r.State != "running" {
				t.Fatalf("return %#v", r)
			}
			data, err := os.ReadFile(file)
			if err != nil || string(data) != "retained" {
				t.Fatal("session lost")
			}
			if f.api.pod.Metadata.UID == before.Metadata.UID || f.api.pod.Metadata.Name != before.Metadata.Name || f.api.creates != 2 || f.api.deletes != 1 || persistent != (f.api.provisions == 1) {
				t.Fatal("unexpected physical lifecycle")
			}
			if f.status(t, "pause").State != "parked" || !f.status(t, "").CanPark {
				t.Fatal("missing history or next cycle")
			}
			if err := f.h.parking.Apply(t.Context(), "worker", f.name, parking.Operation{Action: "park", ID: "pause", ExpectedRevision: f.status(t, "").Revision}); err == nil {
				t.Fatal("operation replay")
			}
			for _, p := range []*leadership.SandboxPod{before, f.api.pod} {
				kinds := map[string]string{}
				for _, raw := range p.Spec.Volumes {
					v, e := classify(raw)
					if e != nil {
						t.Fatal(e)
					}
					kinds[v.Name] = v.Kind
				}
				engine := "emptyDir"
				if persistent {
					engine = "persistentVolumeClaim"
				}
				if kinds["docker-state"] != engine || kinds["retained"] != "persistentVolumeClaim" || kinds["transient"] != "emptyDir" {
					t.Fatalf("storage %v", kinds)
				}
			}
		})
	}
}

func TestManualRestoreRefusals(t *testing.T) {
	for _, cause := range []string{"changed-claim", "changed-volume", "legacy", "create", "canceled"} {
		t.Run(cause, func(t *testing.T) {
			f := newManual(t, false, parkingProfile)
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
			case "legacy":
				f.api.claims[f.name+"-docker-state"] = f.api.claims["data"]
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
			if _, err := f.c.store.SessionInode(f.name, ""); err != nil || f.api.pod != nil || f.api.deletes != 1 || f.api.provisions != 0 {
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
