package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/poolconfig"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

func TestDrainedWorkspaceKeepsItsKey(t *testing.T) {
	f := newManual(t, parkingPool)
	current := f.name
	if !strings.HasPrefix(current, "workspace-") {
		t.Fatal(current)
	}
	s := f.c.store
	if err := s.PrepareSlot(current); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(current, current, f.c.pools["tools"].mappings); err != nil {
		t.Fatal(err)
	}
	if err := s.Retire(current, current); err != nil {
		t.Fatal(err)
	}
	s.Created(current)
	f.c.deployment = "renamed-pool-controller"
	if got, pod, err := f.c.find(t.Context(), "worker", f.c.workspaceName(f.call)); err != nil || got != current || pod != nil {
		t.Fatal(got, err)
	}
	release, err := f.c.locks.acquire(t.Context(), current)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = f.c.locks.acquire(ctx, current); err == nil {
		t.Fatal("independent writer lock")
	}
	release()
	if _, err = f.c.Launch(t.Context(), f.call); err != nil || f.api.creates != 1 {
		t.Fatal("cannot reuse canonical session", err)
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

func TestRejectOldPodKeysBeforeLeadership(t *testing.T) {
	f := newManual(t, parkingPool)
	f.c.client = assignedInventory{f.api}
	if err := f.c.checkInstanceKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Launch(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	if err := f.c.checkInstanceKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	p := &f.api.pod.Metadata
	old := "sbx-" + strings.Repeat("a", 32)
	p.Name = old
	if f.c.checkInstanceKeys(t.Context()) == nil {
		t.Fatal("old physical name accepted")
	}
	p.Name = f.name
	p.Labels[assignmentLabel] = old
	if f.c.checkInstanceKeys(t.Context()) == nil {
		t.Fatal("old assignment accepted")
	}
	delete(p.Labels, assignmentLabel)
	p.Labels[managedLabel] = "paseo-sandbox-controller"
	if f.c.checkInstanceKeys(t.Context()) == nil || f.c.writers.owns(f.api.pod, "worker") {
		t.Fatal("old owner accepted")
	}
}

func TestDistinctWarmSlotAndWriterSweep(t *testing.T) {
	f := newManual(t, parkingPool)
	s := f.c.store
	physical := "workspace-" + strings.Repeat("a", 32)
	assignment := f.name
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
}

func TestOfflineControllerTransferAndRollback(t *testing.T) {
	for _, rounds := range []int{1, 2, 3} {
		t.Run(strconv.Itoa(rounds), func(t *testing.T) { transferAndResume(t, rounds, false) })
	}
	t.Run("shared-optional", func(t *testing.T) { transferAndResume(t, 3, true) })
}

func transferAndResume(t *testing.T, rounds int, optional bool) {
	endpoint := func(name, uid string) TransferEndpoint {
		host := name + ".team.svc"
		base := parkingPool
		if optional {
			base = optionalPool(true)
		}
		pool := strings.Replace(base, `"runAsGroup":1000}`, `"runAsGroup":1000},"env":[{"name":"SERVICE_URL","value":"https://`+host+`:8444"}]`, 1)
		if rounds == 2 {
			// Two mounts of one PVC must still require exactly one data pin.
			pool = strings.Replace(pool, `"emptyDir":{}`, `"persistentVolumeClaim":{"claimName":"data"}`, 1)
		}
		return TransferEndpoint{Name: name, UID: uid, Origin: "https://" + host + ":443", Pools: map[string]json.RawMessage{"tools": json.RawMessage(pool)}}
	}
	plan := TransferPlan{Namespace: "team", Backend: "tools", SessionClaim: "sessions", PodRevision: strings.Repeat("c", 64), From: endpoint("primary-pool-controller", "one"), To: endpoint("tools-pool-controller", "two"), Claims: map[string]claimPin{}, Selections: map[string]map[string]string{}, ActiveWriters: []string{}, ActiveLeases: []string{}, Pods: []string{}, Jobs: []string{}}
	routes := gateway.RouteStore{Directory: t.TempDir()}
	route := gateway.Record{Backend: "tools", Alias: "tools", Pool: "tools", Principal: "worker", Origin: plan.From.origin()}
	key := gateway.WorkspaceKey("client", "sbx-unrelated")
	if err := routes.Save(key, route); err != nil {
		t.Fatal(err)
	}
	f := newManual(t, string(plan.From.Pools["tools"]))
	if optional {
		addBooks(f)
		enabled := map[string]string{}
		for _, m := range f.c.pools["tools"].optional {
			enabled[m.ID] = revision(m)
		}
		plan.Selections[revision([]string{"worker", "tools"})] = enabled
		f.c.mounts.selected = plan.Selections
	}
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
	f.name = f.c.workspaceName(f.call)
	if _, err := f.c.Launch(t.Context(), f.call); err != nil {
		t.Fatal(err)
	}
	original := f.api.pod
	f.park(t)
	creates := 1
	var readyBytes []byte
	if rounds == 3 {
		if f.apply(t, "requeue", "return", f.status(t, "")).State != "restoring" ||
			f.apply(t, "park", "pause-again", f.status(t, "")).State != "parking" {
			t.Fatal("second cycle")
		}
		readyBytes = wireJSON([]readyReceipt{{OperationID: "return", PodUID: f.api.pod.Metadata.UID}})
		f.retire(t, f.api.pod)
		creates++
	}
	inode, err := s.SessionInode(f.name, "")
	if err != nil {
		t.Fatal(err)
	}
	r, seq, err := f.c.parkingRecord(f.name)
	if err != nil {
		t.Fatal(err)
	}
	approvalBytes := r.Launch.Request[approvalKey]
	if optional && len(approvalBytes) == 0 {
		t.Fatal("missing approved revisions")
	}
	readRoutes := func() (RouteExport, error) {
		return plan.TransferRoutes(routes, os.Geteuid(), "")
	}
	source, err := plan.Transfer(s, readRoutes, "")
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func() {
		t.Helper()
		cur, err := plan.Transfer(s, readRoutes, "")
		pending, e := s.PendingTransfer()
		owner, e2 := s.Owner()
		got, e3 := routes.Load(key)
		if err != nil || cur.Digest != source.Digest || e != nil || pending != "" || e2 != nil || owner.Name != "" || e3 != nil || got != route {
			t.Fatal("refusal changed the source", err)
		}
	}
	// The PVC still exists, but its pin is missing from the parked journal.
	badRecord := r
	badRecord.Launch.Claims = maps.Clone(r.Launch.Claims)
	delete(badRecord.Launch.Claims, "data")
	last := filepath.Join(f.root, "parking-"+f.name, strconv.Itoa(seq))
	if len(readyBytes) != 0 {
		for _, invalid := range [][]readyReceipt{
			{{"unknown", r.Launch.PodUID}}, {{"pause", r.Launch.PodUID}}, {{"return", "wrong-writer"}},
			{{"return", r.Launch.PodUID}, {"return", r.Launch.PodUID}},
		} {
			bad := r
			bad.Ready = invalid
			if err = os.WriteFile(last, wireJSON(bad), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := plan.Transfer(s, readRoutes, ""); err == nil {
				t.Fatal("transfer accepted invalid readiness")
			}
			if _, _, err := f.c.parkingRecord(f.name); err == nil {
				t.Fatal("reader accepted invalid readiness")
			}
		}
	}
	if err = os.WriteFile(last, wireJSON(badRecord), 0600); err != nil {
		t.Fatal(err)
	}
	for _, approve := range []string{"", source.Digest} {
		if _, err := plan.Transfer(s, readRoutes, approve); err == nil || !strings.Contains(err.Error(), "rendered storage") {
			t.Fatalf("missing pin not detected: %v", err)
		}
	}
	if err = os.WriteFile(last, wireJSON(r), 0600); err != nil {
		t.Fatal(err)
	}
	unchanged()
	for _, change := range []func(*TransferPlan){
		func(p *TransferPlan) { p.To = endpoint("previous-sandbox-controller", "two") },
		func(p *TransferPlan) { p.Inventory[0].Metadata.UID = p.Inventory[1].Metadata.UID },
		func(p *TransferPlan) { p.Inventory[0].Spec.VolumeName = p.Inventory[1].Spec.VolumeName },
		func(p *TransferPlan) { p.ActiveWriters = []string{"previous"} },
		func(p *TransferPlan) { p.ActiveLeases = nil },
		func(p *TransferPlan) { p.Pods = []string{"unconfirmed"} },
		func(p *TransferPlan) { p.To.Origin = p.From.Origin },
		func(p *TransferPlan) { p.From.UID = "wrong" },
		func(p *TransferPlan) {
			delete(p.Claims, "sessions")
		},
		func(p *TransferPlan) {
			p.To.Pools = map[string]json.RawMessage{"tools": json.RawMessage(strings.Replace(string(p.To.Pools["tools"]), ":8444", ":9444", 1))}
		},
	} {
		bad := plan
		bad.Inventory = slices.Clone(plan.Inventory)
		bad.Claims = maps.Clone(plan.Claims)
		change(&bad)
		q := bad.Inventory[0]
		if _, ok := bad.Claims[q.Metadata.Name]; ok {
			bad.Claims[q.Metadata.Name] = claimPin{q.Metadata.UID, q.Spec.VolumeName}
		}
		if err := bad.check(); err == nil && bad.From.UID != "wrong" {
			t.Fatal("unexpected valid plan")
		}
		readBad := func() (RouteExport, error) { return bad.TransferRoutes(routes, os.Geteuid(), "") }
		for _, approve := range []string{"", source.Digest} {
			if _, err := bad.Transfer(s, readBad, approve); err == nil {
				t.Fatal("unexpected transfer")
			}
		}
		unchanged()
	}
	if _, err = plan.TransferRoutes(routes, os.Geteuid()+1, source.RouteDigest); err == nil {
		t.Fatal("different storage UID accepted")
	}
	path := filepath.Join(routes.Directory, key+".json")
	if err = os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err = plan.Transfer(s, readRoutes, source.Digest); err == nil {
		t.Fatal("unsupported permissions")
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	unchanged()
	for i := 0; i < rounds; i++ {
		report, err := plan.Transfer(s, readRoutes, "")
		if err != nil {
			t.Fatalf("dry run %d: %v", i, err)
		}
		rev := report.Pools["tools"]
		if rev[0][0] == rev[1][0] || rev[0][1] == rev[1][1] || report.Journals != 1 || report.Routes != 1 {
			t.Fatal(report)
		}
		if _, err = plan.Transfer(s, readRoutes, "incorrect"); err == nil {
			t.Fatal("accepted drift")
		}
		if next, err := plan.Transfer(s, readRoutes, report.Digest); err != nil || !next.AwaitingRoutes {
			t.Fatal("expected session interlock", err)
		}
		if _, err := s.CheckOwner(plan.From.Name, plan.From.UID, false); err == nil {
			t.Fatal("old writer not interlocked")
		}
		if _, err := plan.TransferRoutes(routes, os.Geteuid(), report.RouteDigest); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			t.Fatal("route ownership changed")
		}
		testCommitRecovery(t, f, plan, routes, key, readRoutes, report)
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
		if len(readyBytes) != 0 {
			raw, _ := f.journal(t)
			if !bytes.Contains(raw, append([]byte(`"Ready":`), readyBytes...)) || f.status(t, "return").State != "running" {
				t.Fatal("readiness receipt lost or changed")
			}
		}
		if transferred, _, err := f.c.parkingRecord(f.name); err != nil || !bytes.Equal(approvalBytes, transferred.Launch.Request[approvalKey]) {
			t.Fatal("approval evidence changed", err)
		}
		if !f.status(t, "").CanRequeue {
			t.Fatal("destination cannot resume")
		}
		plan.From, plan.To = plan.To, plan.From
	}
	if _, err = f.c.Launch(t.Context(), f.call); err == nil || f.api.creates != creates {
		t.Fatal("automatic replacement")
	}
	if res := f.apply(t, "requeue", "resume", f.status(t, "")); res.State != "restoring" {
		t.Fatal(res)
	}
	if f.api.pod.Metadata.Owners[0].UID != plan.From.UID || f.api.pod.Metadata.Labels[managedLabel] != managedBy || f.api.pod.Metadata.Name != f.name || f.api.creates != creates+1 {
		t.Fatal("wrong resumed identity")
	}
	if got, err := s.SessionInode(f.name, f.name); err != nil || got != inode {
		t.Fatal("resume lost session")
	}
}

// Exercise both sides of each post-rename durability boundary. A completed
// owner with a pending marker must permit verification only, never repair.
func testCommitRecovery(t *testing.T, f *manualFixture, p TransferPlan, routes gateway.RouteStore, key string, read func() (RouteExport, error), report TransferReport) {
	t.Helper()
	s := f.c.store
	_, before, err := s.Parking(f.name)
	if err != nil {
		t.Fatal(err)
	}
	// Lose access to the Gateway readback after the owner has been renamed.
	calls := 0
	_, err = p.Transfer(s, func() (RouteExport, error) {
		calls++
		if calls == 2 {
			return RouteExport{}, os.ErrPermission
		}
		return read()
	}, report.Digest)
	if err == nil || calls != 2 {
		t.Fatal("unexpected success after losing readback")
	}
	owner, err := s.Owner()
	if err != nil || owner.UID != p.To.UID || owner.Digest != report.Digest {
		t.Fatal("rename was not committed")
	}
	ownerPath := filepath.Join(f.root, "pool-owner.json")
	marker := filepath.Join(f.root, "pool-transition")
	journal := filepath.Join(f.root, "parking-"+f.name)
	raw, seq, err := s.Parking(f.name)
	if err != nil || seq != before+1 {
		t.Fatal("wrong journal head")
	}
	reject := func(approve, pending string) {
		t.Helper()
		if _, err := p.Transfer(s, read, approve); err == nil {
			t.Fatal("committed transfer accepted drift")
		}
		if _, err := s.CheckOwner(p.To.Name, p.To.UID, true); err == nil {
			t.Fatal("unlocked destination")
		}
		if got, err := s.PendingTransfer(); err != nil || got != pending {
			t.Fatal("lost interlock")
		}
	}
	reject("wrong", report.Digest)
	setMarker := func(value string) {
		t.Helper()
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(value, marker); err != nil {
			t.Fatal(err)
		}
	}
	wrong := strings.Repeat("a", 64)
	setMarker(wrong)
	reject(report.Digest, wrong)
	setMarker(report.Digest)
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []func(*sessionstorage.Owner){
		func(o *sessionstorage.Owner) { o.Name = "other" },
		func(o *sessionstorage.Owner) { o.UID = "other" },
		func(o *sessionstorage.Owner) { o.Claim = "other" },
		func(o *sessionstorage.Owner) { o.ClaimUID = "other" },
		func(o *sessionstorage.Owner) { o.Volume = "other" },
		func(o *sessionstorage.Owner) { o.Digest = wrong },
		func(o *sessionstorage.Owner) { o.Keys = map[string]string{} },
		func(o *sessionstorage.Owner) {
			o.Keys["workspace-"+strings.Repeat("c", 32)] = "workspace-" + strings.Repeat("a", 32)
		},
	} {
		bad := owner
		bad.Keys = maps.Clone(owner.Keys)
		change(&bad)
		data, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		write(ownerPath, append(data, '\n'))
		reject(report.Digest, report.Digest)
	}
	data, _ := json.Marshal(owner)
	write(ownerPath, append(data, '\n'))
	record, err := routes.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{p.From.origin(), "https://other.team.svc"} {
		bad := record
		bad.Origin = origin
		if err := routes.Save(key, bad); err != nil {
			t.Fatal(err)
		}
		reject(report.Digest, report.Digest)
		if got, err := routes.Load(key); err != nil || got != bad {
			t.Fatal("route repaired on committed retry")
		}
	}
	if err := routes.Save(key, record); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(journal, "1")
	old, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	write(first, append(old, ' '))
	reject(report.Digest, report.Digest)
	write(first, old)
	extra := filepath.Join(journal, strconv.Itoa(seq+1))
	write(extra, raw)
	reject(report.Digest, report.Digest)
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	last := filepath.Join(journal, strconv.Itoa(seq))
	if err := os.Remove(last); err != nil {
		t.Fatal(err)
	}
	reject(report.Digest, report.Digest)
	write(last, raw)
	info, err := os.Stat(ownerPath)
	if err != nil {
		t.Fatal(err)
	}
	// Retry from a retained marker, a replayed unlink and a completed unlink
	// whose final directory sync was never acknowledged.
	for _, cut := range []string{"before unlink", "unlink not durable", "after unlink"} {
		if cut == "unlink not durable" {
			setMarker(report.Digest)
		}
		if next, err := p.Transfer(s, read, report.Digest); err != nil || next.AwaitingRoutes {
			t.Fatalf("%s: %v", cut, err)
		}
		if cur, err := os.Stat(ownerPath); err != nil || !os.SameFile(info, cur) {
			t.Fatal("rewrote committed receipt")
		}
		if got, n, err := s.Parking(f.name); err != nil || n != seq || !bytes.Equal(got, raw) {
			t.Fatal("rewrote committed journal")
		}
	}
}

func TestPoolRevisionsPreserveFieldOrder(t *testing.T) {
	// Use a complete controller fixture so the assertion also exercises the
	// same validation, revision stamps and replacement decision as startup.
	load := func(config string) controllerPool {
		t.Helper()
		source := []byte(config)
		if err := poolconfig.Validate(source, false); err != nil {
			t.Fatal(err)
		}
		var cfg controllerConfig
		if err := json.Unmarshal(source, &cfg); err != nil {
			t.Fatal(err)
		}
		pools, _, err := loadPools(cfg.Pools, leadership.Metadata{Name: "controller", UID: "service"}, "")
		if err != nil {
			t.Fatal(err)
		}
		return pools["tools"]
	}
	current := func(def string) string { return "\"pools\":{\"tools\":" + def + "}" }
	original := load("{" + current(parkingPool) + "}")
	image := `"image":"sandbox:test"`
	worktree := `"worktree":{"claimName":"trees","basePath":"/workspace","subPath":"projects","pathDepth":1}`
	swapped := strings.NewReplacer(image, worktree, worktree, image).Replace(parkingPool)
	for _, reordered := range []string{swapped, strings.Replace(parkingPool, `"claimName":"trees","basePath":"/workspace"`, `"basePath":"/workspace","claimName":"trees"`, 1)} {
		got := load("{" + current(reordered) + "}")
		if got.executionRevision == original.executionRevision || got.settingsRevision == original.settingsRevision {
			t.Fatal("lost the historical ordered hash contract")
		}
	}
}
