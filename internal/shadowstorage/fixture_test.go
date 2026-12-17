//go:build linux

package shadowstorage

import (
	"crypto/sha256"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func held(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("unsafe operation succeeded")
	}
}

func write(t *testing.T, path, value string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	must(t, os.WriteFile(path, []byte(value), 0600))
}

func hash(x string) Digest { return sha256.Sum256([]byte(x)) }

func (s *Snapshot) refresh() {
	s.SnapshotRevision++
	for _, name := range activity {
		s.Quiet[name] = Activity{s.Fence, "quiet"}
	}
}

func ideal(profile, state string) Snapshot {
	c := Capability{1, 1, 30, true, true, true, true, true}
	s := Snapshot{
		Subject: Subject{"workspace-a", "owner-a", 7, "route-a", 4, "barrier-1", "session-a"},
		Fence:   Fence{3, 11}, Host: c, Gateway: c, Provider: c,
		Native: Native{"session-a", "provider", "mode", "format", "root", "account", "agent", "conversation", hash("turn-end")},
		State:  state, PodID: "pod-a", MappedPods: 1, Complete: true, Continuous: true, Sealed: true, Authorized: true, Flushed: true, Restorable: true, Settled: true,
		Layout: Layout{profile, map[string]Volume{}, map[string]Mount{
			"home":       {"home", "home", "/home/example", "rw", true},
			"worktree":   {"home", "worktree", "/work", "rw", true},
			"repository": {"home", "repository", "/repo", "ro", true},
			"sessions":   {"sessions", "sessions", "/var/run/paseo-sessions", "rw", true},
		}},
		Quiet: map[string]Activity{}, Fingerprints: map[string]Digest{},
	}
	for _, k := range fingerprints {
		s.Fingerprints[k] = hash("checkpoint/" + k)
	}
	s.Fingerprints["session-id"] = hash("checkpoint/session-id/" + s.SessionID)
	s.refresh()
	claim := func(name string, size int, shared bool) {
		owner, access := s.WorkspaceID, "ReadWriteOncePod"
		if shared {
			owner, access = "shared", "ReadWriteMany"
		}
		s.Volumes[name] = Volume{"persistent", "claim-" + name, "pv-" + name, owner, "durable", access, size, true, true, true, true, hash("state/" + name)}
	}
	claim("home", 200, true)
	claim("sessions", 5, true)
	if profile == "stack" {
		claim("docker-state", 64, false)
		claim("go-cache", 8, false)
		s.Mounts["docker"] = Mount{"docker-state", "docker", "/var/lib/docker", "rw", true}
		s.Mounts["containerd"] = Mount{"docker-state", "containerd", "/var/lib/containerd", "rw", true}
		s.Mounts["go-cache"] = Mount{"go-cache", "go-cache", "/tmp/go-cache", "rw", true}
	}
	return s
}

func (s *Snapshot) addGit(name string) {
	s.Volumes[name] = Volume{"persistent", "claim-" + name, "pv-" + name, s.WorkspaceID, "durable", "ReadWriteOncePod", 1, true, true, true, true, hash("state/" + name)}
	s.Mounts[name] = Mount{name, name, "/git-state/" + name, "rw", true}
}

type fixture struct {
	store   Store
	o       Snapshot
	cycle   Cycle
	q       Request
	receipt Receipt
}

func fresh(t *testing.T, profile, state string) *fixture {
	t.Helper()
	f := &fixture{store: Store{t.TempDir(), func() uint64 { return 5 }}, o: ideal(profile, state)}
	f.seed(t)
	must(t, f.store.Initialize())
	return f
}

func (f *fixture) source() string { return filepath.Join(f.store.Root, "source") }

func (f *fixture) seed(t *testing.T) {
	for _, m := range f.o.Mounts {
		write(t, filepath.Join(f.source(), m.Volume, m.Source, "data"), "retained-"+m.Source)
	}
	slot := filepath.Join(f.source(), "sessions", "sessions")
	b, err := json.Marshal(f.o.Native)
	must(t, err)
	write(t, filepath.Join(slot, "native.json"), string(b))
	write(t, filepath.Join(slot, "transcript"), "turn-end")
	f.measure(t)
}

func (f *fixture) measure(t *testing.T) {
	for name, v := range f.o.Volumes {
		d, err := tree(filepath.Join(f.source(), name), "")
		must(t, err)
		v.Contents = d
		f.o.Volumes[name] = v
	}
}

func (f *fixture) read(t *testing.T) record {
	t.Helper()
	var rec record
	must(t, f.store.locked(func(r *record) error { rec = *r; return nil }))
	return rec
}

func (f *fixture) detach() {
	f.o.MappedPods = 0
	f.o.Detached = Detachment{f.o.PodID, true, true, true, true, maps.Clone(f.o.Volumes)}
}

func (f *fixture) offer(t *testing.T) {
	f.o.refresh()
	f.o.State = "runnable"
	f.o.Return = Reservation{"return-1", "reservation-1", "writer-b", hash("one-intent"), true, true}
	must(t, f.store.Observe(f.cycle.ID, f.o))
	f.q = Request{f.o.Subject, f.o.Fence, f.cycle.ID, f.cycle.CheckpointID, f.o.Return.RequestID, f.o.Return.ReservationID}
}

// Each stage reopens the filesystem journal with no controller memory.
func (f *fixture) advance(t *testing.T, to string) {
	t.Helper()
	for {
		stage := f.read(t).Stage
		if stage == to {
			return
		}
		s := Store{f.store.Root, f.store.Now}
		switch stage {
		case "resident":
			c, err := s.Seal(f.o, nil)
			must(t, err)
			f.cycle = c
		case "sealed":
			f.o.refresh()
			must(t, s.Observe(f.cycle.ID, f.o))
			must(t, s.Retire(f.cycle, f.o.Fence))
		case "retiring":
			f.o.refresh()
			f.detach()
			must(t, s.Observe(f.cycle.ID, f.o))
			must(t, s.Park(f.cycle, f.o.Fence))
		case "parked":
			f.offer(t)
			must(t, s.ReturnRequested(f.q))
		case "restoring":
			must(t, s.Verify(f.q))
		case "verified":
			r, err := s.Bind(f.q)
			must(t, err)
			f.receipt = r
		default:
			t.Fatalf("cannot reach %s from %s", to, stage)
		}
	}
}
