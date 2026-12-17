//go:build linux

package shadowstorage

import (
	"maps"
	"testing"
)

func veto(t *testing.T, o Snapshot) {
	t.Helper()
	if o.valid(5) && o.canPark() {
		t.Fatal("unsafe observation passed")
	}
}

func TestInventory(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		t.Run(profile, func(t *testing.T) {
			o := ideal(profile, "idle")
			if !o.valid(5) || !o.canPark() {
				t.Fatal("ideal inventory rejected")
			}
			for _, name := range activity {
				for _, state := range []string{"active", "unknown", "missing", "stale"} {
					t.Run(name+"/"+state, func(t *testing.T) {
						o := ideal(profile, "idle")
						switch state {
						case "missing":
							delete(o.Quiet, name)
						case "stale":
							at := o.Fence
							at.SnapshotRevision--
							o.Quiet[name] = Activity{at, "quiet"}
						default:
							o.Quiet[name] = Activity{o.Fence, state}
						}
						veto(t, o)
					})
				}
			}
			for _, name := range fingerprints {
				o := ideal(profile, "idle")
				delete(o.Fingerprints, name)
				veto(t, o)
			}
			for name, m := range o.Mounts {
				t.Run("mount-"+name, func(t *testing.T) {
					for _, change := range []func(*Mount){
						func(m *Mount) { m.Source = "other" },
						func(m *Mount) { m.Direct = false },
						func(m *Mount) { m.Volume = "other" },
						func(m *Mount) { m.Destination = "/work/overlay" },
						func(m *Mount) {
							if m.Access == "rw" {
								m.Access = "ro"
							} else {
								m.Access = "rw"
							}
						},
						func(m *Mount) {
							if name != "worktree" {
								m.Source = "worktree"
							} else {
								m.Source = "home"
							}
						},
					} {
						test := ideal(profile, "idle")
						altered := m
						change(&altered)
						test.Mounts[name] = altered
						veto(t, test)
					}
					test := ideal(profile, "idle")
					delete(test.Mounts, name)
					veto(t, test)
				})
			}
			o.Volumes["unknown"] = o.Volumes["home"]
			veto(t, o)
		})
	}
}

func TestEphemeralStorage(t *testing.T) {
	for _, id := range []string{"one", "two", "three"} {
		o := ideal("stack", "idle")
		o.WorkspaceID = id
		for _, k := range []string{"docker-state", "go-cache"} {
			v := o.Volumes[k]
			v.Owner = id
			o.Volumes[k] = v
		}
		if !o.valid(5) {
			t.Fatal(id)
		}
		v := o.Volumes["go-cache"]
		v.Kind, v.Owner, v.Access, v.Retained = "pod-owned", o.PodID, "ReadWriteOnce", false
		o.Volumes["go-cache"] = v
		veto(t, o)
		o.Quiet = nil
		o.Complete = false
		veto(t, o)
	}
	for _, name := range []string{"git-logs", "git-worktrees", "git-admin-logs", "git-submodule-logs"} {
		o := ideal("stack", "idle")
		o.addGit(name)
		v := o.Volumes[name]
		v.Kind = "emptyDir"
		o.Volumes[name] = v
		veto(t, o)
	}
}

func TestEveryClaim(t *testing.T) {
	for name := range ideal("stack", "idle").Volumes {
		for variant, change := range map[string]func(*Volume){
			"missing":   nil,
			"claim":     func(v *Volume) { v.ClaimUID = "new" },
			"pv":        func(v *Volume) { v.PVUID = "new" },
			"owner":     func(v *Volume) { v.Owner = "other" },
			"class":     func(v *Volume) { v.Class = "other" },
			"content":   func(v *Volume) { v.Contents = hash("changed") },
			"teardown":  func(v *Volume) { v.TeardownFree = false },
			"access":    func(v *Volume) { v.Access = "ReadWriteOnce" },
			"retention": func(v *Volume) { v.Retained = false },
			"legacy":    func(v *Volume) { v.Kind = "legacy" },
		} {
			t.Run(name+"/"+variant, func(t *testing.T) {
				f := fresh(t, "stack", "idle")
				f.advance(t, "sealed")
				f.o.refresh()
				if change == nil {
					delete(f.o.Volumes, name)
				} else {
					v := f.o.Volumes[name]
					change(&v)
					f.o.Volumes[name] = v
				}
				held(t, f.store.Observe(f.cycle.ID, f.o))
				held(t, f.store.Retire(f.cycle, f.o.Fence))
			})
		}
	}
}

func TestDiscoveryAndLifecycle(t *testing.T) {
	for _, name := range []string{"host", "gateway", "provider"} {
		for _, change := range []func(*Capability){
			func(c *Capability) { *c = Capability{} }, func(c *Capability) { c.Until = 5 },
			func(c *Capability) { c.Authorities = 2 }, func(c *Capability) { c.Version = 2 },
			func(c *Capability) { c.Receipts = false }, func(c *Capability) { c.ExactSession = false },
			func(c *Capability) { c.ConditionalClose = false }, func(c *Capability) { c.RetainAll = false },
			func(c *Capability) { c.Barrier = false },
		} {
			o := ideal("stack", "idle")
			change(map[string]*Capability{"host": &o.Host, "gateway": &o.Gateway, "provider": &o.Provider}[name])
			veto(t, o)
		}
	}
	for _, state := range []string{"completed", "ended", "failed", "canceled", "safety-stop", "archived", "unknown", "runnable"} {
		veto(t, ideal("standard", state))
	}
	for _, change := range []func(*Snapshot){
		func(o *Snapshot) { o.Settled = false }, func(o *Snapshot) { o.MappedPods = 0 }, func(o *Snapshot) { o.MappedPods = 2 },
		func(o *Snapshot) { o.Restorable = false }, func(o *Snapshot) { o.Flushed = false }, func(o *Snapshot) { o.Authorized = false },
		func(o *Snapshot) { o.Complete = false }, func(o *Snapshot) { o.Continuous = false }, func(o *Snapshot) { o.SafetyStop = true },
		func(o *Snapshot) { o.Terminal = true }, func(o *Snapshot) { o.Canceled = true }, func(o *Snapshot) { o.Sealed = false },
	} {
		o := ideal("stack", "stopped")
		change(&o)
		veto(t, o)
	}
}

func TestRetirementProof(t *testing.T) {
	for name, change := range map[string]func(*Snapshot){
		"old-pod":     func(o *Snapshot) { o.Detached.OldPod = "other" },
		"terminating": func(o *Snapshot) { o.Detached.PodGone = false },
		"writer":      func(o *Snapshot) { o.Detached.WriterStopped = false },
		"exclusive":   func(o *Snapshot) { o.Detached.BindingExclusive = false },
		"session":     func(o *Snapshot) { o.Detached.SessionRetired = false },
		"replacement": func(o *Snapshot) { o.MappedPods = 1 },
		"handoff":     func(o *Snapshot) { delete(o.Quiet, "handoff") },
		"shared":      func(o *Snapshot) { delete(o.Quiet, "shared-refs") },
	} {
		t.Run(name, func(t *testing.T) {
			f := fresh(t, "stack", "gated")
			f.advance(t, "retiring")
			f.o.refresh()
			f.detach()
			change(&f.o)
			held(t, f.store.Observe(f.cycle.ID, f.o))
			held(t, f.store.Park(f.cycle, f.o.Fence))
			if f.read(t).Stage != "retiring" {
				t.Fatal("released without proof")
			}
		})
	}
	for name := range ideal("stack", "idle").Volumes {
		f := fresh(t, "stack", "gated")
		f.advance(t, "retiring")
		f.o.refresh()
		f.detach()
		delete(f.o.Detached.Claims, name)
		held(t, f.store.Observe(f.cycle.ID, f.o))
		held(t, f.store.Park(f.cycle, f.o.Fence))
	}
}

func TestChangedEvidence(t *testing.T) {
	changes := map[string]func(*Snapshot){
		"native-thread": func(o *Snapshot) { o.Native.Thread += "x" },
		"provider":      func(o *Snapshot) { o.Native.Provider += "x" },
		"mode":          func(o *Snapshot) { o.Native.Mode += "x" },
		"format":        func(o *Snapshot) { o.Native.Format += "x" },
		"tail":          func(o *Snapshot) { o.Native.Transcript = hash("lost") },
		"parent":        func(o *Snapshot) { o.Native.Parent += "x" },
		"account":       func(o *Snapshot) { o.Native.Account += "x" },
		"agent":         func(o *Snapshot) { o.Native.Agent += "x" },
		"fallback":      func(o *Snapshot) { o.Fallback = true },
		"conversation":  func(o *Snapshot) { o.Native.Conversation += "x" },
	}
	for _, key := range fingerprints {
		changes["digest-"+key] = func(o *Snapshot) { o.Fingerprints[key] = hash("different") }
	}
	for _, key := range []string{"pending-prompt", "permission", "reply", "decision", "queued-launch", "setup", "child"} {
		changes[key] = func(o *Snapshot) { delete(o.Quiet, key) }
	}
	for name, change := range changes {
		for _, stage := range []string{"sealed", "verified"} {
			t.Run(stage+"/"+name, func(t *testing.T) {
				f := fresh(t, "standard", "paused")
				f.advance(t, stage)
				if stage == "sealed" {
					f.o.refresh()
				}
				change(&f.o)
				held(t, f.store.Observe(f.cycle.ID, f.o))
				held(t, f.store.Retire(f.cycle, f.o.Fence))
				_, err := f.store.Bind(f.q)
				held(t, err)
				if !f.read(t).Invalid {
					t.Fatal("lost invalidation")
				}
			})
		}
	}
}

func TestFingerprintAndMappingChanges(t *testing.T) {
	f := fresh(t, "stack", "idle")
	f.o.addGit("git-worktrees")
	f.seed(t)
	f.advance(t, "sealed")
	f.o.refresh()
	m := f.o.Mounts["git-worktrees"]
	m.Source = "different-admin"
	f.o.Mounts = maps.Clone(f.o.Mounts)
	f.o.Mounts["git-worktrees"] = m
	held(t, f.store.Observe(f.cycle.ID, f.o))
}
