//go:build linux

package shadowstorage

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeCacheOnly(t *testing.T) {
	// Two sparse synthetic artifacts. The retained runtime claim cannot
	// contribute any provisioned capacity, regardless of logical file length.
	t.Setenv("GOTMPDIR", "/dev/shm")
	t.Setenv("TMPDIR", "/dev/shm")
	f := cacheFixture(t, false, 2<<30)
	f.o.Rebuild.DedicatedGo = false
	a := f.reclaim(t)
	if a.RebuildItems != 2 || a.SimulatedPrunedBytes != 4<<30 || a.EligibleClaimBytes != 0 {
		t.Fatal(a)
	}
	held(t, f.store.ConfirmReturn(f.read(t).expectedReturn()))
	f.provision(a)
	f.o.Rehydration.Provisioned = false
	f.advance(t, "bound")
	if f.store.Lookup(f.q).Status != "bound" || f.read(t).Capacity != nil {
		t.Fatal("incorrect runtime claim accounting")
	}
}

func TestNoPartialRuntimePruning(t *testing.T) {
	for why, change := range map[string]func(*RebuildProof){
		"tag-only":          func(p *RebuildProof) { p.Recipe.Index = Digest{} },
		"missing-layer":     func(p *RebuildProof) { p.Recipe.Layers[0] = Digest{} },
		"missing-platform":  func(p *RebuildProof) { p.Recipe.Platform = Digest{} },
		"foreign-reference": func(p *RebuildProof) { p.Recipe.Exclusive = false },
		"hidden-snapshot":   func(p *RebuildProof) { p.Recipe.GraphComplete = false },
		"no-access":         func(p *RebuildProof) { p.Recipe.Authorized = false },
		"local":             func(p *RebuildProof) { p.LocalOnly = true },
		"custom":            func(p *RebuildProof) { p.CustomVolume = true },
		"database":          func(p *RebuildProof) { p.Database = true },
		"writable":          func(p *RebuildProof) { p.Writable = true },
		"unverified":        func(p *RebuildProof) { p.Reproducible = false },
		"expiry":            func(p *RebuildProof) { p.Recipe.Until = 5 },
		"recipe":            func(p *RebuildProof) { p.Recipe.Instructions = p.Recipe.Platform },
	} {
		t.Run(why, func(t *testing.T) {
			f := cacheFixture(t, false, 128)
			p := f.o.Rebuild.Files[imageItem]
			change(&p)
			f.o.Rebuild.Files[imageItem] = p
			f.advance(t, "sealed")
			a := f.read(t).Plan.accounting()
			if a.RebuildItems != 1 || a.SimulatedPrunedBytes != 0 {
				t.Fatal("mixed or incomplete runtime plan", a)
			}
		})
	}
}

func TestCapacitySettlement(t *testing.T) {
	raw, err := os.ReadFile("testdata/capacity-return-v1.json")
	must(t, err)
	var example CapacityReturn
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	must(t, decoder.Decode(&example))
	if example.Version != CapacityVersion || example.ProvisionedReturnedBytes != 8<<30 || example.UsableCreditBytes != 0 || !example.FinalizersSettled {
		t.Fatal("wire drift")
	}
	f := selective(t)
	f.advance(t, "parked")
	held(t, f.store.ConfirmReturn(f.read(t).expectedReturn()))
	a := f.reclaim(t)
	r := f.read(t)
	if r.Capacity != nil {
		t.Fatal("credit before independent evidence")
	}
	for _, change := range []func(*CapacityReturn){
		func(p *CapacityReturn) { p.FinalizersSettled = false },
		func(p *CapacityReturn) { p.OwnerGeneration++ },
		func(p *CapacityReturn) { p.RouteGeneration++ },
		func(p *CapacityReturn) { p.ProviderTerm-- },
		func(p *CapacityReturn) { p.ClaimUID = "wrong" },
		func(p *CapacityReturn) { p.VolumeUID = "wrong" },
		func(p *CapacityReturn) { p.CycleID = "other" },
		func(p *CapacityReturn) { p.PoolID = "wrong" },
		func(p *CapacityReturn) { p.Topology = "wrong" },
		func(p *CapacityReturn) { p.AuthorityID = "unknown" },
		func(p *CapacityReturn) { p.UsableCreditBytes = 1 },
		func(p *CapacityReturn) { p.ProvisionedReturnedBytes = 72 << 30 },
		func(p *CapacityReturn) { p.OperationID = "other" },
		func(p *CapacityReturn) { p.StorageClass = "other" },
	} {
		proof := r.expectedReturn()
		change(&proof)
		held(t, f.store.ConfirmReturn(proof))
	}
	f.confirm(t)
	f.provision(a)
	f.advance(t, "bound")
	if f.read(t).Capacity.UsableCreditBytes != 0 {
		t.Fatal("granted capacity")
	}
}

func TestRequirementsRechecked(t *testing.T) {
	for _, why := range []string{"expired", "lost-input", "owner", "route", "inventory", "mount", "prompt", "nested", "socket", "docker", "direct-exec", "firecracker"} {
		t.Run(why, func(t *testing.T) {
			f := selective(t)
			f.advance(t, "sealed")
			f.o.refresh()
			switch why {
			case "expired":
				f.store.Now = func() uint64 { return 25 }
			case "lost-input":
				must(t, os.Remove(material(f.store.Root, f.o.Rebuild.Files[goItem].Recipe.Toolchain)))
			case "owner":
				f.o.OwnerGeneration++
			case "route":
				f.o.RouteGeneration++
			case "inventory":
				delete(f.o.Rebuild.Files, goItem)
			case "mount":
				f.o.Mounts["other"] = f.o.Mounts["home"]
			case "prompt":
				delete(f.o.Quiet, "pending-prompt")
			case "nested":
				write(t, filepath.Join(f.source(), "home/worktree/nested/new"), "change")
			default:
				delete(f.o.Quiet, why)
			}
			_ = f.store.Observe(f.cycle.ID, f.o)
			held(t, f.store.Retire(f.cycle, f.o.Fence))
			if f.read(t).Stage != "sealed" {
				t.Fatal("stale proof accepted")
			}
		})
	}
}

func TestNoRebuildReplay(t *testing.T) {
	for _, state := range []string{"idle", "gated"} {
		t.Run(state, func(t *testing.T) {
			f := selective(t)
			f.o.State = state
			a := f.reclaim(t)
			f.confirm(t)
			f.provision(a)
			f.advance(t, "verified")
			before := f.read(t)
			f.store = Store{f.store.Root, f.store.Now}
			held(t, f.store.Verify(f.q))
			if f.read(t).Candidate != before.Candidate {
				t.Fatal("second build")
			}
			f.advance(t, "bound")
			held(t, f.store.Verify(f.q))
			if result := f.store.Lookup(f.q); result.Status != "bound" || *result.Receipt != f.receipt {
				t.Fatal("lost verified outcome")
			}
		})
	}
}

func TestNoReclaimWithoutSupport(t *testing.T) {
	for _, why := range []string{"unsupported", "no-inventory", "no-authority", "mixed"} {
		f := selective(t)
		switch why {
		case "unsupported":
			f.o.Rebuild.Supported = false
		case "no-inventory":
			f.o.Rebuild.Files = nil
		case "no-authority":
			f.o.Rebuild.Allocation.AuthorityID = ""
		case "mixed":
			write(t, filepath.Join(f.source(), "go-cache/unknown"), "essential")
			f.measure(t)
		}
		f.advance(t, "parked")
		_, err := f.store.Reclaim(f.cycle, f.o.Fence)
		held(t, err)
		f.advance(t, "bound")
		if f.read(t).Capacity != nil {
			t.Fatal("unproved release")
		}
	}
}

// Cross the recipe deadline while the host capabilities remain valid.
// The first read by inputs is still authorized. Bind also checks the request
// first. Expire during tree verification or just before journal publication.
func TestExpiryDuringCommit(t *testing.T) {
	for _, tc := range []struct {
		step       string
		validReads int
	}{{"settle", 1}, {"settle", 2}, {"bind", 2}, {"bind", 3}, {"lookup", 2}} {
		t.Run(tc.step, func(t *testing.T) {
			f := selective(t)
			a := f.reclaim(t)
			if tc.step != "settle" {
				f.confirm(t)
				f.provision(a)
				f.advance(t, "verified")
				if tc.step == "lookup" {
					f.advance(t, "bound")
				}
			}
			before := f.read(t)
			reads := 0
			f.store.Now = func() uint64 {
				reads++
				if reads <= tc.validReads {
					return 24
				}
				return 25
			}
			switch tc.step {
			case "settle":
				held(t, f.store.ConfirmReturn(before.expectedReturn()))
			case "bind":
				_, err := f.store.Bind(f.q)
				held(t, err)
			case "lookup":
				unknown(t, f.store.Lookup(f.q))
			}
			after := f.read(t)
			if reads <= tc.validReads || after.Stage != before.Stage || (before.Capacity == nil && after.Capacity != nil) || (before.Receipt == nil && after.Receipt != nil) {
				t.Fatal("expiry failed to fence the dependent transition")
			}
		})
	}
}
