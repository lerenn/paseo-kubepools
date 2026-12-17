package preservation

import (
	"crypto/sha256"
	"reflect"
	"strings"
	"testing"
)

func digest(value string) Fingerprint { return sha256.Sum256([]byte(value)) }

func initial(profile string) Cut {
	return Cut{Target: Target{
		Workspace: "workspace-a", Owner: "owner-a", Route: "route-v1", Profile: profile,
		PodUID: "pod-a", Generation: 7,
	}, Epoch: 3, Revision: 12}
}

// This idealized inventory intentionally assumes capabilities that do not
// exist today. No collector, cluster names, transcripts or file contents.
func synthetic(at Cut) Inventory {
	in := Inventory{
		At: at, PodResolved: true, Complete: true, HostSealed: true,
		RouteAuthorized: true, Flushed: true, SessionRestorable: true,
		Volumes: map[string]Evidence[Volume]{}, Mounts: map[string]Evidence[Mount]{},
		Writers: map[string]Evidence[string]{}, Processes: map[string]Evidence[string]{},
		State: map[string]Evidence[Fingerprint]{},
	}
	claim := func(name string, size int, owner, mode string) {
		in.Volumes[name] = Evidence[Volume]{at, Volume{
			Kind: "persistent", ClaimUID: "claim-" + name, PVUID: "pv-" + name, Class: "durable",
			Owner: owner, Access: mode, GiB: size, State: digest(name),
			Bound: true, Retained: true, TeardownFree: true, OwnershipVerified: true,
		}}
	}
	mount := func(name, volume, destination string) {
		in.Mounts[name] = Evidence[Mount]{at, Mount{
			Volume: volume, ClaimUID: "claim-" + volume, Source: name, Destination: destination,
			Access: "rw", Direct: true,
		}}
	}
	claim("home", 200, "shared", "ReadWriteMany")
	claim("sessions", 5, "shared", "ReadWriteMany")
	mount("home", "home", "/home/example")
	mount("worktree", "home", "/work")
	mount("repository", "home", "/repo")
	mount("sessions", "sessions", "/var/run/paseo-sessions")
	if at.Profile == "stack" {
		claim("docker-state", 64, at.Workspace, "ReadWriteOncePod")
		claim("go-cache", 8, at.Workspace, "ReadWriteOncePod")
		mount("docker", "docker-state", "/var/lib/docker")
		mount("containerd", "docker-state", "/var/lib/containerd")
		mount("go-cache", "go-cache", "/tmp/go-cache")
	}
	for _, k := range strings.Fields("session worktree repository shared-refs shared-home other-mounts daemon runtime") {
		in.Writers[k] = Evidence[string]{at, "quiet"}
	}
	for _, k := range strings.Fields("exec direct-exec detached terminal service socket forward docker firecracker handoff replacement demand writable-layer unknown-children") {
		in.Processes[k] = Evidence[string]{at, "quiet"}
	}
	for _, k := range strings.Fields("session-id session-format transcript head index staged unstaged untracked ignored nested symlinks modes shared-refs objects git-admin git-logs") {
		in.State[k] = Evidence[Fingerprint]{at, digest(k)}
	}
	return in
}

func requireVeto(t *testing.T, r Report, kind, name string) Finding {
	t.Helper()
	for _, f := range r {
		if f.Kind == kind && f.Name == name && !f.Pass && f.Reason != "" && !r.AllowsSimulation() {
			return f
		}
	}
	t.Fatalf("no explained veto for %s/%s", kind, name)
	return Finding{}
}

func TestThreeStackLayouts(t *testing.T) {
	// All three share the same reported storage shape. Vary only opaque
	// identities. Unknown activity stays unknown, even on a Ready pod.
	for _, id := range []string{"a", "b", "c"} {
		t.Run(id, func(t *testing.T) {
			at := initial("stack")
			at.Workspace, at.PodUID = "workspace-"+id, "pod-"+id
			in := synthetic(at)
			for _, name := range []string{"docker-state", "go-cache"} {
				v := in.Volumes[name]
				v.Value.ClaimUID += id
				v.Value.PVUID += id
				if name == "go-cache" {
					v.Value.Kind, v.Value.Owner, v.Value.Access, v.Value.Retained = "pod-owned", at.PodUID, "ReadWriteOnce", false
				}
				in.Volumes[name] = v
				for key, m := range in.Mounts {
					if m.Value.Volume == name {
						m.Value.ClaimUID = v.Value.ClaimUID
						in.Mounts[key] = m
					}
				}
			}
			// Cache alone vetoes even the most optimistic other evidence.
			r := Assess(at, in)
			if f := requireVeto(t, r, "volume", "go-cache"); !f.Fresh || !strings.Contains(f.Reason, "pod-owned") {
				t.Fatal(f)
			}
			for _, f := range r {
				if !f.Pass && f.Name != "go-cache" {
					t.Fatal(f)
				}
			}

			in.HostSealed, in.Complete, in.Flushed, in.SessionRestorable = false, false, false, false
			in.Writers, in.Processes, in.State = nil, nil, nil
			for _, name := range []string{"git-logs", "git-worktrees", "git-admin-logs", "git-submodule-logs", "docker-socket", "direct-exec", "firecracker"} {
				in.Volumes[name] = Evidence[Volume]{at, Volume{Kind: "emptyDir"}}
				in.Mounts[name] = Evidence[Mount]{at, Mount{Volume: name}}
			}
			r = Assess(at, in)
			requireVeto(t, r, "volume", "go-cache")
			requireVeto(t, r, "inventory", "host")
			requireVeto(t, r, "writer", "session")
			requireVeto(t, r, "process", "direct-exec")
			for name, v := range in.Volumes {
				if v.Value.Kind == "emptyDir" {
					requireVeto(t, r, "volume", name)
					requireVeto(t, r, "mount", name)
				}
			}
			if newLedger(at).advance(event{Expected: cursor{at, resident}, Observed: in}) {
				t.Fatal("unsafe retirement intent")
			}
		})
	}
}

func TestEvidenceCoverage(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		t.Run(profile, func(t *testing.T) {
			at := initial(profile)
			in := synthetic(at)
			before := freeze(in)
			r := Assess(at, in)
			if !r.AllowsSimulation() || !reflect.DeepEqual(in, before) || !reflect.DeepEqual(r, Assess(at, in)) {
				t.Fatal("synthetic case rejected, changed or nondeterministic", r)
			}
			checkCoverage(t, in, "writer", in.Writers)
			checkCoverage(t, in, "process", in.Processes)
			checkCoverage(t, in, "state", in.State)
			checkCoverage(t, in, "volume", in.Volumes)
			checkCoverage(t, in, "mount", in.Mounts)
			for kind, group := range map[string]map[string]Evidence[string]{"writer": in.Writers, "process": in.Processes} {
				for name, original := range group {
					for _, value := range []string{"active", "unknown", "shared", ""} {
						group[name] = Evidence[string]{at, value}
						requireVeto(t, Assess(at, in), kind, name)
					}
					group[name] = original
				}
			}
		})
	}
}

func checkCoverage[T comparable](t *testing.T, in Inventory, kind string, group map[string]Evidence[T]) {
	t.Helper()
	for name, original := range group {
		delete(group, name)
		if requireVeto(t, Assess(in.At, in), kind, name).Fresh {
			t.Fatal("missing marked fresh")
		}
		stale := original
		stale.At.Revision--
		group[name] = stale
		if requireVeto(t, Assess(in.At, in), kind, name).Fresh {
			t.Fatal("stale marked fresh")
		}
		group[name] = Evidence[T]{At: in.At}
		requireVeto(t, Assess(in.At, in), kind, name)
		group["unexpected"] = original
		requireVeto(t, Assess(in.At, in), kind, "unexpected")
		delete(group, "unexpected")
		group[name] = original
	}
}

func TestUnsafeEvidence(t *testing.T) {
	at := initial("stack")
	for name, invalidate := range map[string]func(*Inventory){
		"coverage": func(in *Inventory) { in.Complete = false },
		"pod":      func(in *Inventory) { in.PodResolved = false },
		"host":     func(in *Inventory) { in.HostSealed = false },
		"route":    func(in *Inventory) { in.RouteAuthorized = false },
		"session":  func(in *Inventory) { in.SessionRestorable = false },
		"flush":    func(in *Inventory) { in.Flushed = false },
	} {
		in := synthetic(at)
		invalidate(&in)
		requireVeto(t, Assess(at, in), "inventory", name)
	}
	for _, invalidate := range []func(*Volume){
		func(v *Volume) { v.Kind = "legacy" },
		func(v *Volume) { v.Kind = "emptyDir" },
		func(v *Volume) { v.ClaimUID = "claim-sessions" },
		func(v *Volume) { v.PVUID = "pv-home" },
		func(v *Volume) { v.GiB-- },
		func(v *Volume) { v.Access = "ReadWriteOnce" },
		func(v *Volume) { v.Class = "" },
		func(v *Volume) { v.Owner = "other" },
		func(v *Volume) { v.Bound = false },
		func(v *Volume) { v.Retained = false },
		func(v *Volume) { v.TeardownFree = false },
		func(v *Volume) { v.OwnershipVerified = false },
		func(v *Volume) { v.State = Fingerprint{} },
	} {
		in := synthetic(at)
		v := in.Volumes["docker-state"]
		invalidate(&v.Value)
		in.Volumes["docker-state"] = v
		requireVeto(t, Assess(at, in), "volume", "docker-state")
	}
	for _, invalidate := range []func(*Mount){
		func(m *Mount) { m.Access = "ro" },
		func(m *Mount) { m.Direct = false },
		func(m *Mount) { m.ClaimUID = "other" },
		func(m *Mount) { m.Source = "../state" },
		func(m *Mount) { m.Source = "docker" },
		func(m *Mount) { m.Destination = "/work/overlay" },
		func(m *Mount) { m.Destination = "/other" },
	} {
		in := synthetic(at)
		m := in.Mounts["containerd"]
		invalidate(&m.Value)
		in.Mounts["containerd"] = m
		requireVeto(t, Assess(at, in), "mount", "containerd")
	}
	at.Profile = "unknown"
	requireVeto(t, Assess(at, synthetic(at)), "inventory", "profile")
	at.Profile = "standard"
	at.PodUID = ""
	requireVeto(t, Assess(at, synthetic(at)), "inventory", "pod")
}
