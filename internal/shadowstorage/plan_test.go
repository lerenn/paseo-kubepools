//go:build linux

package shadowstorage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	goItem    = "go-cache/go-cache/data"
	buildItem = "docker-state/docker/cache/build"
	imageItem = "docker-state/containerd/images/base"
)

func selective(t *testing.T) *fixture { return cacheFixture(t, true, 128) }

func cacheFixture(t *testing.T, mixed bool, size int64) *fixture {
	f := fresh(t, "stack", "idle")
	f.o.Rebuild = Manifest{Allocation: Allocation{"storage-a", "pool-a", "zone-a"}, NewClaimUID: "new-cache", NewPVUID: "new-pv", Supported: true, CacheOnlyRuntime: true, DedicatedGo: true, Files: map[string]RebuildProof{}}
	for _, k := range []string{"docker", "containerd"} {
		must(t, os.Rename(filepath.Join(f.source(), "docker-state", k, "data"), filepath.Join(f.store.Root, k+"-seed")))
	}
	must(t, os.Rename(filepath.Join(f.source(), goItem), filepath.Join(f.store.Root, "go-seed")))
	items := map[string]string{goItem: "go-cache", buildItem: "build-cache", imageItem: "image"}
	if mixed {
		items["docker-state/docker/images/local"] = "image"
		items["docker-state/docker/cache/user"] = "build-cache"
		items["docker-state/containerd/cache/volume"] = "build-cache"
		items["docker-state/containerd/images/db"] = "image"
		write(t, filepath.Join(f.source(), "docker-state/docker/unknown"), "protected extent")
	}
	for name, kind := range items {
		pin := func(key string) Digest {
			data := key + "-" + name
			d := hash(data)
			write(t, material(f.store.Root, d), data)
			return d
		}
		recipe := Recipe{Source: pin("source"), Dependencies: pin("dependencies"), Toolchain: pin("compiler"), Platform: pin("platform"), Instructions: pin("recipe"),
			GraphComplete: true, Exclusive: true, Authorized: true, Until: 25}
		if name != goItem {
			recipe.Index = pin("index")
			recipe.Config = pin("config")
			recipe.Layers = []Digest{pin("layer1"), pin("layer2")}
		}
		path := filepath.Join(f.source(), name)
		must(t, os.MkdirAll(filepath.Dir(path), 0700))
		length := size
		if name == goItem {
			length = 128
		}
		must(t, build(path, recipe, length, 0600))
		digest, err := output(path)
		must(t, err)
		k, _, _ := strings.Cut(name, "/")
		v := f.o.Volumes[k]
		proof := RebuildProof{At: f.o.Fence, Kind: kind, ClaimUID: v.ClaimUID, PVUID: v.PVUID, Contents: digest, Recipe: recipe, Inventoried: true, Isolated: true, Reproducible: true, ColdSafe: true}
		switch filepath.Base(name) {
		case "local":
			proof.LocalOnly = true
		case "user":
			proof.Writable = true
		case "db":
			proof.Database = true
		case "volume":
			proof.CustomVolume = true
		}
		f.o.Rebuild.Files[name] = proof
	}
	f.measure(t)
	return f
}

func (f *fixture) confirm(t *testing.T) {
	t.Helper()
	r := f.read(t)
	proof := r.expectedReturn()
	must(t, f.store.ConfirmReturn(proof))
	held(t, f.store.ConfirmReturn(proof))
	got, err := f.store.Progress()
	must(t, err)
	if got.Capacity == nil || *got.Capacity != proof || proof.UsableCreditBytes != 0 {
		t.Fatal("incorrect settlement")
	}
}

func (f *fixture) reclaim(t *testing.T) Accounting {
	t.Helper()
	f.advance(t, "parked")
	a, err := f.store.Reclaim(f.cycle, f.o.Fence)
	must(t, err)
	return a
}

func (f *fixture) provision(a Accounting) {
	at := f.o.Fence
	at.SnapshotRevision++
	f.o.Rehydration = Rehydration{At: at, PlanID: a.PlanID, ColdSafe: true}
	if a.EligibleClaimBytes > 0 {
		v := f.o.Volumes["go-cache"]
		v.ClaimUID, v.PVUID, v.Contents = f.o.Rebuild.NewClaimUID, f.o.Rebuild.NewPVUID, Digest{}
		f.o.Rehydration.Provisioned = true
		f.o.Rehydration.Cache = v
		f.o.Rehydration.CacheMount = f.o.Mounts["go-cache"]
	}
}

func TestSelectiveRestore(t *testing.T) {
	f := selective(t)
	f.advance(t, "retiring")
	_, err := f.store.Reclaim(f.cycle, f.o.Fence)
	held(t, err)
	a := f.reclaim(t)
	if a.RebuildItems != 1 || a.EligibleClaimBytes != 8<<30 || a.SimulatedPrunedBytes != 0 {
		t.Fatal(a)
	}
	r := f.read(t)
	if r.Plan.CycleID != f.cycle.ID || r.Plan.CheckpointID != f.cycle.CheckpointID {
		t.Fatal("plan drift")
	}
	for path, it := range r.Plan.Items {
		_, err := os.Lstat(filepath.Join(f.store.Root, r.Cold, path))
		if path == goItem {
			if it.Action != "rebuild" || !os.IsNotExist(err) {
				t.Fatal(path)
			}
		} else if it.Action != "preserve" || err != nil {
			t.Fatal(path, err)
		}
	}
	// Lose the reply, reconstruct the plan and reject a second effect.
	f.store = Store{f.store.Root, f.store.Now}
	_, err = f.store.Reclaim(f.cycle, f.o.Fence)
	held(t, err)
	progress, err := f.store.Progress()
	must(t, err)
	if progress.Reclaimed == nil || *progress.Reclaimed != a || progress.Cycle != f.cycle {
		t.Fatal("missing durable reclaim result")
	}
	if got := f.read(t); got.Cold != r.Cold || got.Plan.accounting() != a {
		t.Fatal("duplicate reclaim")
	}
	f.confirm(t)
	f.provision(a)
	f.advance(t, "bound")
	got := f.store.Lookup(f.q)
	if got.Status != "bound" || *got.Receipt != f.receipt {
		t.Fatal("lost restoration")
	}
	for _, name := range []string{r.Source, r.CheckpointID, f.read(t).Candidate} {
		must(t, checkTree(filepath.Join(f.store.Root, name), f.o))
	}
}

func TestRetainMixedClaim(t *testing.T) {
	for _, why := range []string{"unknown", "shared", "no-recipe", "incomplete", "not-dedicated", "cold-unsafe", "unverified", "identity"} {
		t.Run(why, func(t *testing.T) {
			f := selective(t)
			p := f.o.Rebuild.Files[goItem]
			switch why {
			case "unknown":
				write(t, filepath.Join(f.source(), "go-cache/go-cache/unclassified"), "keep")
				f.measure(t)
			case "shared":
				p.Isolated = false
			case "no-recipe":
				must(t, os.Remove(material(f.store.Root, p.Recipe.Source)))
			case "incomplete":
				p.Inventoried = false
			case "not-dedicated":
				f.o.Rebuild.DedicatedGo = false
			case "cold-unsafe":
				p.ColdSafe = false
			case "unverified":
				p.Reproducible = false
			case "identity":
				p.ClaimUID = "other"
			}
			f.o.Rebuild.Files[goItem] = p
			f.advance(t, "parked")
			if _, err := f.store.Reclaim(f.cycle, f.o.Fence); err == nil {
				t.Fatal("mixed claim released")
			}
			a := f.read(t).Plan.accounting()
			if a.EligibleClaimBytes != 0 || a.SimulatedPrunedBytes != 0 || f.read(t).Plan.Items[goItem].Action != "preserve" {
				t.Fatal(a)
			}

			f.advance(t, "bound")
		})
	}
}

func TestReclaimVeto(t *testing.T) {
	for _, why := range []string{"stale", "manifest", "missing", "barrier", "demand", "writer", "mount"} {
		t.Run(why, func(t *testing.T) {
			f := selective(t)
			if why == "stale" {
				p := f.o.Rebuild.Files[imageItem]
				p.At.SnapshotRevision--
				f.o.Rebuild.Files[imageItem] = p
				_, err := f.store.Seal(f.o, nil)
				held(t, err)
				return
			}
			f.advance(t, "parked")
			switch why {
			case "missing":
				must(t, os.Remove(material(f.store.Root, f.o.Rebuild.Files[goItem].Recipe.Source)))
			case "demand":
				must(t, f.store.Demand(f.cycle.ID))
			default:
				switch why {
				case "barrier":
					f.o.Continuous = false
				case "manifest":
					delete(f.o.Rebuild.Files, goItem)
				case "writer":
					f.o.Detached.WriterStopped = false
				case "mount":
					delete(f.o.Mounts, "go-cache")
				}
				f.o.refresh()
				held(t, f.store.Observe(f.cycle.ID, f.o))
			}
			a, err := f.store.Reclaim(f.cycle, f.o.Fence)
			held(t, err)
			if a != (Accounting{}) || f.read(t).Cold != "" {
				t.Fatal("uncommitted reclaim credited")
			}
		})
	}
}

func TestFailedRehydration(t *testing.T) {
	for _, why := range []string{"missing-claim", "wrong-successor", "wrong-mount", "wrong-access", "wrong-class", "stale", "cold-unsafe", "alias", "cold-corrupt", "partial", "recipe-changed", "missing-plan"} {
		t.Run(why, func(t *testing.T) {
			f := selective(t)
			a := f.reclaim(t)
			f.confirm(t)
			f.provision(a)
			switch why {
			case "missing-claim":
				f.o.Rehydration.Provisioned = false
			case "wrong-successor":
				f.o.Rehydration.Cache.ClaimUID = "unapproved"
			case "wrong-mount":
				f.o.Rehydration.CacheMount.Destination = "/different"
			case "wrong-access":
				f.o.Rehydration.Cache.Access = "ReadWriteMany"
			case "wrong-class":
				f.o.Rehydration.Cache.Class = "other"
			case "stale":
				f.o.Rehydration.At.ProviderTerm--
			case "cold-unsafe":
				f.o.Rehydration.ColdSafe = false
			case "alias":
				f.o.Rehydration.Cache.PVUID = f.o.Volumes["home"].PVUID
			case "missing-plan":
				f.o.Rehydration.PlanID = Digest{}
			}
			f.offer(t)
			switch why {
			case "cold-corrupt", "partial", "recipe-changed":
				must(t, f.store.ReturnRequested(f.q))
				r := f.read(t)
				input := material(f.store.Root, f.o.Rebuild.Files[goItem].Recipe.Source)
				switch why {
				case "partial":
					must(t, os.Remove(input))
				case "recipe-changed":
					write(t, input, "wrong bytes")
				case "cold-corrupt":
					write(t, filepath.Join(f.store.Root, r.Cold, "home/worktree/data"), "changed")
				}
				held(t, f.store.Verify(f.q))
				held(t, f.store.Verify(f.q))
				if f.read(t).Candidate != "" {
					t.Fatal("partial candidate published")
				}
			default:
				held(t, f.store.ReturnRequested(f.q))
			}
			_, err := f.store.Bind(f.q)
			held(t, err)
			unknown(t, f.store.Lookup(f.q))
		})
	}
}

func TestUnexpectedCacheReplacement(t *testing.T) {
	for _, runtimeOnly := range []bool{false, true} {
		f := cacheFixture(t, false, 128)
		f.o.Rebuild.DedicatedGo = false
		if runtimeOnly {
			f.provision(f.reclaim(t))
		} else {
			f.o.Rebuild.Supported = false
			f.advance(t, "parked")
		}
		f.o.Rehydration.Provisioned = true
		f.o.Rehydration.Cache = f.o.Volumes["go-cache"]
		f.o.Rehydration.Cache.ClaimUID = "unrequested"
		f.offer(t)
		held(t, f.store.ReturnRequested(f.q))
		unknown(t, f.store.Lookup(f.q))
	}
}

func TestInterruptedBuildHolds(t *testing.T) {
	f := selective(t)
	a := f.reclaim(t)
	f.confirm(t)
	f.provision(a)
	f.advance(t, "restoring")
	pin := material(f.store.Root, f.o.Rebuild.Files[goItem].Recipe.Source)
	offline := filepath.Join(f.store.Root, "offline")
	must(t, os.Rename(pin, offline))
	held(t, f.store.Verify(f.q))
	must(t, os.Rename(offline, pin))

	// Even with all inputs back, a new leader cannot infer that the first
	// build had no effect. Only an explicit reconciliation could resolve it.
	s := Store{Root: f.store.Root, Now: f.store.Now}
	held(t, s.FenceAbsent(f.q))
	held(t, s.ReturnRequested(f.q))
	held(t, s.Verify(f.q))
	_, err := s.Bind(f.q)
	held(t, err)
	unknown(t, s.Lookup(f.q))
	f.o.Sealed = false
	f.o.refresh()
	held(t, s.Observe(f.cycle.ID, f.o))
	f.o.Sealed = true
	f.o.refresh()
	held(t, s.Observe(f.cycle.ID, f.o))
	r := f.read(t)
	if !r.Invalid || r.Stage != "building" || r.Receipt != nil || r.Candidate != "" {
		t.Fatal("unresolved rebuild lost its fence")
	}
}
