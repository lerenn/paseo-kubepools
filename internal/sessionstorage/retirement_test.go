package sessionstorage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckRetirementNeverRebinds(t *testing.T) {
	s, root := testStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.PrepareSlot(firstPod))
	s.Created(firstPod)
	must(s.Activate(firstPod, workspace, nil))
	inode, err := s.SessionInode(workspace, firstPod)
	must(err)
	must(s.CheckRetirement(workspace, firstPod, inode))
	slot := filepath.Join(root, "slots", firstPod)
	source := filepath.Join(slot, workspace)
	dest := filepath.Join(root, "workspaces", workspace)
	must(os.Rename(source, dest))
	must(s.CheckRetirement(workspace, firstPod, inode))
	if s.CheckRetirement(workspace, secondPod, inode) == nil || s.CheckRetirement(workspace, firstPod, inode+1) == nil ||
		s.CheckRetirement("../"+workspace, firstPod, inode) == nil || s.CheckRetirement(workspace, "../"+firstPod, inode) == nil {
		t.Fatal("invalid source accepted")
	}
	if _, err := s.SessionInode(workspace, firstPod); err == nil {
		t.Fatal("interrupted retirement authorized activation")
	}
	must(os.Symlink(dest, source))
	if s.CheckRetirement(workspace, firstPod, inode) == nil {
		t.Fatal("slot symlink accepted")
	}
	must(os.Remove(source))
	extra := filepath.Join(slot, secondPod)
	must(os.Mkdir(extra, 0700))
	if s.CheckRetirement(workspace, firstPod, inode) == nil {
		t.Fatal("unexpected second source accepted")
	}
	must(os.Remove(extra))
	must(os.Rename(dest, dest+"-original"))
	must(os.Symlink(dest+"-original", dest))
	if s.CheckRetirement(workspace, firstPod, inode) == nil {
		t.Fatal("destination symlink accepted")
	}
	must(os.Remove(dest))
	must(os.Rename(dest+"-original", dest))
	if got, err := s.BoundPod(workspace); err != nil || got != firstPod {
		t.Fatal("check released binding", err)
	}
	must(s.Retire(firstPod, workspace))
	must(s.CheckRetirement(workspace, firstPod, inode))
	if got, err := s.SessionInode(workspace, ""); err != nil || got != inode {
		t.Fatal("wrong session after retry", err)
	}
}

func TestRetainedActivationCuts(t *testing.T) {
	for _, cut := range []string{"vacant", "bound-only", "moved", "competing", "unbound-target", "wrong-pod", "no-slot", "wrong-inode", "wrong-writer", "extra", "missing"} {
		t.Run(cut, func(t *testing.T) {
			s, root := testStore(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(s.PrepareSlot(firstPod))
			s.Created(firstPod)
			must(s.Activate(firstPod, workspace, nil))
			inode, err := s.SessionInode(workspace, firstPod)
			must(err)
			must(s.Retire(firstPod, workspace))
			if cut != "no-slot" {
				must(s.PrepareSlot(secondPod))
				s.Created(secondPod)
			}
			source := filepath.Join(root, "workspaces", workspace)
			slot := filepath.Join(root, "slots", secondPod)
			target := filepath.Join(slot, workspace)
			binding := filepath.Join(root, "bindings", workspace)
			switch cut {
			case "bound-only", "moved", "competing":
				must(os.Symlink(secondPod, binding))
				if cut != "bound-only" {
					must(os.Rename(source, target))
				}
				if cut == "competing" {
					must(os.Mkdir(source, 0700))
				}
			case "unbound-target":
				must(os.Mkdir(target, 0700))
			case "wrong-pod":
				must(os.Symlink(firstPod, binding))
			case "wrong-inode":
				inode++
			case "extra":
				must(os.Mkdir(filepath.Join(slot, firstPod), 0700))
			case "missing":
				must(os.Rename(source, source+"-saved"))
			}
			before, err := s.BoundPod(workspace)
			must(err)
			err = s.ActivateRetained(workspace, secondPod, inode, cut != "wrong-writer")
			if cut == "vacant" || cut == "moved" {
				must(err)
				must(s.ActivateRetained(workspace, secondPod, inode, false))
				if got, err := s.SessionInode(workspace, secondPod); err != nil || got != inode {
					t.Fatal("lost original session", err)
				}
				return
			}
			if err == nil {
				t.Fatal("uncertain activation accepted")
			}
			if b, e := s.BoundPod(workspace); e != nil || b != before {
				t.Fatal("binding changed", e)
			}
			if cut == "missing" {
				if _, e := os.Lstat(source); !os.IsNotExist(e) {
					t.Fatal("session initialized")
				}
			}
			if cut == "bound-only" {
				if _, e := os.Lstat(target); !os.IsNotExist(e) {
					t.Fatal("interrupted retirement reversed")
				}
			}
		})
	}
}
