package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

func TestDrainedWorkspaceKeepsItsKey(t *testing.T) {
	f := newManual(t, parkingPool)
	current, old := workspaceid.Pair(f.name)
	if !strings.HasPrefix(f.name, "workspace-") || current == old {
		t.Fatal(f.name)
	}
	s := f.c.store
	if err := s.PrepareSlot(old); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(old, old, f.c.pools["tools"].mappings); err != nil {
		t.Fatal(err)
	}
	if err := s.Retire(old, old); err != nil {
		t.Fatal(err)
	}
	s.Created(old)
	f.c.deployment = "renamed-pool-controller"
	if got, pod, err := f.c.find(t.Context(), "worker", f.c.workspaceName(f.call)); err != nil || got != old || pod != nil {
		t.Fatal(got, err)
	}
	release, err := f.c.locks.acquire(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = f.c.locks.acquire(ctx, current); err == nil {
		t.Fatal("independent writer lock")
	}
	release()
	if err = os.Mkdir(filepath.Join(f.root, "workspaces", current), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = f.c.Launch(t.Context(), f.call); err == nil || f.api.creates != 0 {
		t.Fatal("duplicate ownership permitted")
	}
}

type assignedInventory struct{ *parkingAPI }

func (a assignedInventory) ListWorkspacePods(_ context.Context, selector string) ([]leadership.WorkspacePod, error) {
	if a.pod == nil {
		return nil, nil
	}
	if strings.Contains(selector, assignmentLabel+"=") && !strings.Contains(selector, assignmentLabel+"="+slotWorkspace(a.pod)) {
		return nil, nil
	}
	return []leadership.WorkspacePod{*a.pod}, nil
}

func TestMixedWarmSlotAndWriterSweep(t *testing.T) {
	for _, physicalPrefix := range []string{"sbx-", "workspace-"} {
		for _, assignmentPrefix := range []string{"sbx-", "workspace-"} {
			t.Run(physicalPrefix+assignmentPrefix, func(t *testing.T) {
				f := newManual(t, parkingPool)
				s := f.c.store
				physical := physicalPrefix + strings.Repeat("a", 32)
				assignment := assignmentPrefix + strings.TrimPrefix(f.name, "workspace-")
				m, err := f.c.pools["tools"].build(physical, "worker", f.call.Body, nil)
				if err != nil {
					t.Fatal(err)
				}
				pod, err := f.api.CreateWorkspace(t.Context(), m.object)
				if err != nil {
					t.Fatal(err)
				}
				pod.Metadata.Labels[poolLabel] = "tools"
				pod.Metadata.Labels[assignmentLabel] = assignment
				if physicalPrefix == "sbx-" {
					pod.Metadata.Labels[managedLabel] = legacyManager
				}
				inventory := assignedInventory{f.api}
				f.c.warm.client = inventory
				f.c.writers.client = inventory
				if err = s.PrepareSlot(physical); err != nil {
					t.Fatal(err)
				}
				if err = s.Activate(physical, assignment, f.c.pools["tools"].mappings); err != nil {
					t.Fatal(err)
				}
				s.Created(physical)
				inode, err := s.SessionInode(assignment, physical)
				if err != nil {
					t.Fatal(err)
				}
				name, p, err := f.c.find(t.Context(), "worker", f.name)
				if err != nil || name != assignment || p == nil || p.Metadata.Name != physical {
					t.Fatal("wrong workspace", name, err)
				}
				if path, err := sessionstorage.SlotSubPath(physical); err != nil || path != "data/slots/"+physical {
					t.Fatal(path, err)
				}
				pod.Metadata.Owners[0].UID = "different"
				if _, _, err = f.c.find(t.Context(), "worker", f.name); err == nil {
					t.Fatal("foreign owner accepted")
				}
				pod.Metadata.Owners[0].UID = "service"
				if err = f.api.DeleteWorkspace(t.Context(), pod, true); err != nil {
					t.Fatal(err)
				}
				stoppedContainers(t, pod)
				if err = f.c.writers.retireWriters(t.Context(), func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				if got, err := s.SessionInode(assignment, ""); err != nil || got != inode || f.api.pod != nil {
					t.Fatalf("writer sweep lost session %d %v", got, err)
				}
			})
		}
	}
}

func TestOfflineControllerTransferAndRollback(t *testing.T) {
	endpoint := func(name, uid string) TransferEndpoint {
		host := name + ".team.svc"
		pool := strings.Replace(parkingPool, `"runAsGroup":1000}`, `"runAsGroup":1000},"env":[{"name":"SERVICE_URL","value":"https://`+host+`:8444"}]`, 1)
		return TransferEndpoint{Name: name, UID: uid, Origin: "https://" + host + ":443", Pools: map[string]json.RawMessage{"tools": json.RawMessage(pool)}}
	}
	plan := TransferPlan{Namespace: "team", Backend: "tools", SessionClaim: "sessions", PodRevision: strings.Repeat("c", 64), From: endpoint("tools-sandbox-controller", "one"), To: endpoint("tools-pool-controller", "two"), Claims: map[string]claimPin{}, Selections: map[string]map[string]string{}, ActiveWriters: []string{}, ActiveLeases: []string{}, Pods: []string{}, Jobs: []string{}}
	routes := gateway.RouteStore{Directory: t.TempDir()}
	route := gateway.Record{Backend: "tools", Alias: "tools", Pool: "tools", Principal: "worker", Origin: plan.From.origin()}
	key := gateway.WorkspaceKey("client", "sbx-unrelated")
	if err := routes.Save(key, route); err != nil {
		t.Fatal(err)
	}
	f := newManual(t, parkingPool)
	f.call.Workspace = strings.TrimPrefix(gateway.WorkspacePath(key, route.Alias), "/v1/sandboxes/")
	s := f.c.store
	for name, q := range f.api.claims {
		q.Metadata.Annotations = map[string]string{"example.org/original-owner": "one"}
		plan.Inventory = append(plan.Inventory, *q)
		plan.Claims[name] = claimPin{q.Metadata.UID, q.Spec.VolumeName}
	}
	use := func(ep TransferEndpoint) {
		c, err := ep.load(plan)
		if err != nil {
			t.Fatal(err)
		}
		f.c.pools = c.pools
		f.c.writers.serviceName, f.c.writers.serviceUID = ep.Name, ep.UID
		f.c.releaseRevision = plan.PodRevision
	}
	use(plan.From)
	f.c.legacyWorkspaceNames = true
	f.name = f.c.workspaceName(f.call)
	if _, err := f.c.Launch(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	original := f.api.pod
	f.park(t)
	f.c.legacyWorkspaceNames = false
	inode, err := s.SessionInode(f.name, "")
	if err != nil {
		t.Fatal(err)
	}
	// Model a historical receipt issued before the managed-by label changed.
	r, seq, err := f.c.parkingRecord(f.name)
	if err != nil {
		t.Fatal(err)
	}
	plan.From.LegacyLabels = true
	r.Launch.Shape, err = plan.From.shape(f.c, r.Launch)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AppendParking(f.name, seq, wireJSON(r)); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*TransferPlan){
		func(p *TransferPlan) { p.ActiveWriters = []string{"previous"} },
		func(p *TransferPlan) { p.ActiveLeases = nil },
		func(p *TransferPlan) { p.Pods = []string{"unconfirmed"} },
		func(p *TransferPlan) { p.To.Origin = p.From.Origin },
		func(p *TransferPlan) { p.From.UID = "wrong" },
		func(p *TransferPlan) {
			p.Inventory = append([]leadership.VolumeClaim{}, p.Inventory...)
			p.Inventory[0].Metadata.UID = "replacement"
		},
		func(p *TransferPlan) {
			p.To.Pools = map[string]json.RawMessage{"tools": json.RawMessage(strings.Replace(string(p.To.Pools["tools"]), ":8444", ":9444", 1))}
		},
	} {
		bad := plan
		change(&bad)
		if _, err := bad.Transfer(s, routes, ""); err == nil {
			t.Fatal("unexpected transfer")
		}
	}
	for i := 0; i < 3; i++ {
		report, err := plan.Transfer(s, routes, "")
		if err != nil {
			t.Fatalf("dry run %d: %v", i, err)
		}
		rev := report.Pools["tools"]
		if rev[0][0] == rev[1][0] || rev[0][1] == rev[1][1] || report.Journals != 1 || report.Routes != 1 {
			t.Fatal(report)
		}
		if _, err = plan.Transfer(s, routes, "incorrect"); err == nil {
			t.Fatal("accepted drift")
		}
		if _, err = plan.Transfer(s, routes, report.Digest); err != nil {
			t.Fatal(err)
		}
		if _, err = s.CheckOwner(plan.From.Name, plan.From.UID, false); err == nil {
			t.Fatal("previous writer allowed")
		}
		owner, err := s.CheckOwner(plan.To.Name, plan.To.UID, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := routes.Load(key)
		if err != nil || got.Origin != plan.To.origin() {
			t.Fatal(got, err)
		}
		if got, err := s.SessionInode(f.name, ""); err != nil || got != inode {
			t.Fatal("session changed")
		}
		if original.Metadata.Owners[0].UID != "one" || f.api.claims["sessions"].Metadata.Annotations["example.org/original-owner"] != "one" {
			t.Fatal("mutated old identity")
		}
		use(plan.To)
		f.c.keys = owner.Keys
		plan.From, plan.To = plan.To, plan.From
	}
	if _, err = f.c.Launch(t.Context(), f.call); err == nil || f.api.creates != 1 {
		t.Fatal("automatic replacement")
	}
	if res := f.apply(t, "requeue", "resume", f.status(t, "")); res.State != "restoring" {
		t.Fatal(res)
	}
	if f.api.pod.Metadata.Owners[0].UID != "two" || f.api.pod.Metadata.Name != f.name || f.api.creates != 2 {
		t.Fatal("wrong resumed identity")
	}
	if got, err := s.SessionInode(f.name, f.name); err != nil || got != inode {
		t.Fatal("resume lost session")
	}
}
