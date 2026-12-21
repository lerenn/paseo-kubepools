package sessionstorage

import (
	"bytes"
	"errors"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Parking is controller-only state outside the directories mounted into pods.
// Use a separate immutable entry per transition. An exclusive link arbitrates
// concurrent writers even if both controllers read the same old head.
func (s *Store) Parking(name string) ([]byte, int, error) {
	if !workspaceid.Valid(name) {
		return nil, 0, errors.New("invalid parking target")
	}
	dir := filepath.Join(s.root, "parking-"+name)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	n := len(entries)
	if n == 0 {
		return nil, 0, nil
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return nil, 0, errors.New("invalid parking directory")
		}
	}
	file, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(n)), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return nil, 0, errors.New("invalid parking record")
	}
	return raw, n, nil
}

func (s *Store) AppendParking(name string, previous int, raw []byte) error {
	if !workspaceid.Valid(name) || previous < 0 || len(raw) == 0 || len(raw) > 1<<20 {
		return errors.New("invalid parking record")
	}
	dir := filepath.Join(s.root, "parking-"+name)
	if err := s.ensureDirectory(dir, os.ModeSetgid|0700); err != nil {
		return err
	}
	if err := s.syncDirectory(s.root); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.root, ".parking-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Link(f.Name(), filepath.Join(dir, strconv.Itoa(previous+1))); err != nil {
		return err
	}
	if err = s.syncDirectory(dir); err != nil {
		return err
	}
	got, n, err := s.Parking(name)
	if err != nil || n != previous+1 || !bytes.Equal(got, raw) {
		return errors.New("parking commit unconfirmed")
	}
	return nil
}

// SessionInode follows the same directory through Retire and Activate. Never
// initialize an empty replacement when the parked directory is missing.
func (s *Store) SessionInode(name, pod string) (uint64, error) {
	if !workspaceid.Valid(name) || pod != "" && !workspaceid.Valid(pod) {
		return 0, ErrBound
	}
	current, err := s.BoundPod(name)
	if err != nil || current != pod {
		return 0, ErrBound
	}
	path := filepath.Join(s.workspaces, name)
	if pod != "" {
		path = filepath.Join(s.slots, pod, name)
	}
	info, err := os.Lstat(path)
	if err != nil || !ownedDirectory(info, s.uid, s.gid) {
		return 0, ErrBound
	}
	return info.Sys().(*syscall.Stat_t).Ino, nil
}

// RestoreSlot rebinds an existing session without initializing any missing
// directory. A failed move keeps the binding, blocking other writers.
func (s *Store) RestoreSlot(name string, inode uint64) error {
	if current, err := s.SessionInode(name, ""); err != nil || current != inode || inode == 0 {
		return ErrBound
	}
	slot := filepath.Join(s.slots, name)
	target := filepath.Join(slot, name)
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return ErrBound
	}
	if err := os.Symlink(name, filepath.Join(s.bindings, name)); err != nil {
		return err
	}
	if err := s.syncDirectory(s.bindings); err != nil {
		return err
	}
	if err := s.move(filepath.Join(s.workspaces, name), target); err != nil {
		return err
	}
	if current, err := s.SessionInode(name, name); err != nil || current != inode {
		return ErrBound
	}
	return nil
}
