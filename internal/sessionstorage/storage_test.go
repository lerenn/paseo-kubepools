package sessionstorage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const (
	firstPod  = "workspace-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secondPod = "workspace-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	workspace = "workspace-cccccccccccccccccccccccccccccccc"
)

func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, os.ModeSetgid|0700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(root, uint32(os.Getuid()), uint32(os.Getgid()), SyncDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Initialize(); err != nil {
		t.Fatal(err)
	}
	return s, root
}

func TestSessionSurvivesWriterReplacement(t *testing.T) {
	s, root := testStore(t)
	mappings := []Mapping{
		{Harness: "claude", ConfigDir: "/home/paseo/.claude", Directory: "projects"},
		{Harness: "codex", ConfigDir: "/home/paseo/.codex", Directory: "sessions"},
	}
	for _, pod := range []string{firstPod, secondPod} {
		if err := s.PrepareSlot(pod); err != nil {
			t.Fatal(err)
		}
		s.Created(pod)
	}
	if err := s.Activate(firstPod, workspace, mappings); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join("claude", "projects", "session.jsonl")
	state := []byte("{\"session\":\"existing\"}\n")
	if err := os.WriteFile(filepath.Join(root, "slots", firstPod, workspace, transcript), state, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(secondPod, workspace, mappings); !errors.Is(err, ErrBound) {
		t.Fatalf("second writer should be blocked, got %v", err)
	}
	orphans, err := s.UnboundOrphans(nil)
	if err != nil || !reflect.DeepEqual(orphans, []string{secondPod}) {
		t.Fatalf("orphan collection included bound writer: %v, %v", orphans, err)
	}
	if err := s.Retire(firstPod, workspace); err != nil {
		t.Fatal(err)
	}
	if err := s.Retire(firstPod, workspace); err != nil {
		t.Fatalf("retirement retry: %v", err)
	}
	if err := s.Activate(secondPod, workspace, mappings); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(secondPod, workspace, mappings); err != nil {
		t.Fatalf("activation retry: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "slots", secondPod, workspace, transcript))
	if err != nil || string(got) != string(state) {
		t.Fatalf("persisted transcript = %q, %v", got, err)
	}
}

func TestResumeAfterBindingBeforeMove(t *testing.T) {
	s, root := testStore(t)
	if err := s.PrepareSlot(firstPod); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(firstPod, filepath.Join(root, "bindings", workspace)); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(firstPod, workspace, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "slots", firstPod, workspace)); err != nil {
		t.Fatal(err)
	}
}

func TestRollingRecordCompatibility(t *testing.T) {
	s, _ := testStore(t)
	record := json.RawMessage(`{"name":"first","phase":"retiring"}`)
	if err := s.SaveHandoff(record); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadHandoff()
	if err != nil || string(got) != string(record) {
		t.Fatalf("record = %s, %v", got, err)
	}
	for range 2 {
		if err := s.ClearHandoff(); err != nil {
			t.Fatal(err)
		}
	}
	got, err = s.LoadHandoff()
	if err != nil || got != nil {
		t.Fatalf("cleared record = %s, %v", got, err)
	}
}

func TestMountSyncMode(t *testing.T) {
	const mount = "7 1 0:10 /export /sessions rw - nfs4 server:/export "
	for _, options := range []string{"rw,soft", "rw,softerr"} {
		if _, err := MountSyncMode(mount+options, Root, true); err == nil {
			t.Errorf("allowed unsafe NFS options %q", options)
		}
	}
	if got, err := MountSyncMode(mount+"rw,hard", Root, true); err != nil || got != SyncNFSExport {
		t.Fatalf("mode = %q, %v", got, err)
	}
	if _, err := MountSyncMode(mount+"rw,hard", "/session", false); err == nil {
		t.Fatal("allowed missing exact mount")
	}
}

func TestRecoverTranscriptAcrossInterruptedMoves(t *testing.T) {
	const session = "original session\n"
	const transcript = "session.jsonl"
	mappings := []Mapping{{Harness: "claude", ConfigDir: "/home/paseo/.claude", Directory: "projects"}}

	for _, phase := range []string{"before activation rename", "after activation rename", "after retirement rename"} {
		t.Run(phase, func(t *testing.T) {
			store, root := testStore(t)
			if err := store.PrepareSlot(firstPod); err != nil {
				t.Fatal(err)
			}
			parked := filepath.Join(root, "workspaces", workspace)
			active := filepath.Join(root, "slots", firstPod, workspace)
			directory := filepath.Join("claude", "projects")
			binding := filepath.Join(root, "bindings", workspace)

			// Materialize the exact filesystem state left by a process exit around rename(2).
			location := parked
			if phase == "after activation rename" {
				location = active
			}
			if err := os.MkdirAll(filepath.Join(location, directory), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(location, directory, transcript), []byte(session), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(firstPod, binding); err != nil {
				t.Fatal(err)
			}

			restarted, err := Open(root, uint32(os.Getuid()), uint32(os.Getgid()), SyncDirectory)
			if err != nil {
				t.Fatal(err)
			}
			if phase != "after retirement rename" {
				if err := restarted.Activate(firstPod, workspace, mappings); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(active, directory, transcript))
				if err != nil || string(got) != session {
					t.Fatalf("active transcript = %q, %v", got, err)
				}
			}
			if err := restarted.Retire(firstPod, workspace); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(parked, directory, transcript))
			if err != nil || string(got) != session {
				t.Fatalf("durable transcript = %q, %v", got, err)
			}
			for _, absent := range []string{active, binding} {
				if _, err := os.Lstat(absent); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("retirement should remove %s, got %v", absent, err)
				}
			}
		})
	}
}

func TestRejectIncompatibleStorageBeforeLeadership(t *testing.T) {
	const old = "sbx-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := SlotSubPath(old); err == nil {
		t.Fatal("old physical slot accepted")
	}
	for _, path := range []string{"workspaces/" + old, "parking-" + old, "slots/" + old, "bindings/" + old, "bindings/" + workspace} {
		t.Run(path, func(t *testing.T) {
			s, root := testStore(t)
			if err := s.CheckInstanceKeys(); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, path)
			if filepath.Dir(target) == s.bindings {
				if err := os.Symlink(old, target); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			if err := s.CheckInstanceKeys(); err == nil {
				t.Fatal("incompatible store accepted")
			}
			if _, err := os.Lstat(target); err != nil {
				t.Fatal("modified old key", err)
			}
		})
	}
}
