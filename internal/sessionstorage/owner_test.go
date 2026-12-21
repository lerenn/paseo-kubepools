package sessionstorage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommittedOwnerDurabilityCuts(t *testing.T) {
	for _, cut := range []string{"sync rename", "readback", "unlink", "sync unlink"} {
		t.Run(cut, func(t *testing.T) {
			s, _ := testStore(t)
			o := Owner{Name: "new", UID: "two", Claim: "data", ClaimUID: "uid", Volume: "pv", Digest: strings.Repeat("a", 64), Keys: map[string]string{}}
			if err := s.BeginTransfer(o.Digest); err != nil {
				t.Fatal(err)
			}
			if err := s.BeginTransfer(strings.Repeat("b", 64)); err == nil {
				t.Fatal("different plan admitted")
			}
			if err := s.CommitOwner(o); err != nil {
				t.Fatal(err)
			}
			stop := errors.New("interrupted")
			syncs := 0
			err := s.finishTransfer(o, o.Digest, func() error {
				if cut == "readback" {
					return stop
				}
				return nil
			}, func(path string) error {
				syncs++
				if cut == "sync rename" && syncs == 1 || cut == "sync unlink" && syncs == 2 {
					return stop
				}
				return s.syncDirectory(path)
			}, func(path string) error {
				if cut == "unlink" {
					return stop
				}
				return os.Remove(path)
			})
			if !errors.Is(err, stop) {
				t.Fatal("missed interruption", err)
			}
			pending, err := s.PendingTransfer()
			if err != nil || (pending == "") != (cut == "sync unlink") {
				t.Fatal("wrong durable marker", err)
			}
			if _, err := s.CheckOwner("old", "one", false); err == nil {
				t.Fatal("old writer allowed")
			}
			if _, err := s.CheckOwner(o.Name, o.UID, true); (err == nil) != (pending == "") {
				t.Fatal("incorrect startup interlock")
			}
			verified := false
			if err := s.FinishTransfer(o, pending, func() error { verified = true; return nil }); err != nil || !verified {
				t.Fatal("unconfirmed recovery", err)
			}
			if _, err := s.CheckOwner(o.Name, o.UID, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOwnerRequiresPrivateRegularReceipt(t *testing.T) {
	s, dir := testStore(t)
	o := Owner{Name: "new", UID: "two", Claim: "data", ClaimUID: "uid", Volume: "pv", Digest: strings.Repeat("a", 64), Keys: map[string]string{}}
	if err := s.BeginTransfer(o.Digest); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitOwner(o); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTransfer(o, o.Digest, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	check := func(valid bool) {
		t.Helper()
		if _, err := s.CheckOwner(o.Name, o.UID, true); (err == nil) != valid {
			t.Fatal("unexpected receipt check", err)
		}
	}
	path := filepath.Join(dir, ownerFile)
	check(true)
	s.uid++
	check(false)
	s.uid--
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	check(false)
}
