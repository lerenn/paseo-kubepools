package sessionstorage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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
	raw, err := parkingEntry(dir, n)
	return raw, n, err
}

func parkingEntry(dir string, n int) ([]byte, error) {
	file, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(n)), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return nil, errors.New("invalid parking record")
	}
	return raw, nil
}

// ParkingDigest binds the complete immutable journal, including the exact
// bytes to be appended. A retry may find the last link already installed.
func (s *Store) ParkingDigest(name string, count int, appendRaw []byte) (string, error) {
	if !workspaceid.Valid(name) || count < 1 {
		return "", errors.New("invalid parking target")
	}
	dir := filepath.Join(s.root, "parking-"+name)
	if err := s.syncDirectory(dir); err != nil {
		return "", err
	}
	h := sha256.New()
	for seq := 1; seq <= count; seq++ {
		data, err := parkingEntry(dir, seq)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		h.Write(sum[:])
	}
	if len(appendRaw) != 0 {
		sum := sha256.Sum256(appendRaw)
		h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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
	return s.bindRetained(name, name, inode)
}

// ActivateRetained never initializes storage. Only a verified successor may
// bind a vacant slot. Exec and PUT retries can use a completed move, never
// a binding left by interrupted retirement.
func (s *Store) ActivateRetained(name, pod string, inode uint64, successor bool) error {
	bound, err := s.BoundPod(name)
	if err != nil {
		return err
	}
	if bound == "" && successor {
		return s.bindRetained(name, pod, inode)
	}
	if bound == "" || bound != pod || s.CheckRetirement(name, pod, inode) != nil {
		return ErrBound
	}
	if got, err := s.SessionInode(name, pod); err != nil || got != inode {
		return ErrBound
	}
	if err := s.syncDirectory(filepath.Join(s.slots, pod)); err != nil {
		return err
	}
	return s.syncDirectory(s.workspaces)
}

func (s *Store) bindRetained(name, pod string, inode uint64) error {
	slot, err := child(s.slots, pod)
	if err != nil {
		return err
	}
	info, err := os.Lstat(slot)
	if err != nil || !ownedDirectory(info, s.uid, s.gid) {
		return ErrBound
	}
	entries, err := os.ReadDir(slot)
	if err != nil || len(entries) != 0 {
		return ErrBound
	}
	if current, err := s.SessionInode(name, ""); err != nil || current != inode || inode == 0 {
		return ErrBound
	}
	if err := os.Symlink(pod, filepath.Join(s.bindings, name)); err != nil {
		return err
	}
	if err := s.syncDirectory(s.bindings); err != nil {
		return err
	}
	if err := s.move(filepath.Join(s.workspaces, name), filepath.Join(slot, name)); err != nil {
		return err
	}
	if got, err := s.SessionInode(name, pod); err != nil || got != inode {
		return ErrBound
	}
	return nil
}

// CheckRetirement recognizes both sides of Retire's rename under the
// controller's assignment lock. The old binding can outlive the move. Never
// accept that state for activation, restore, or a different physical writer.
func (s *Store) CheckRetirement(name, pod string, inode uint64) error {
	if inode == 0 || !workspaceid.Valid(name) || !workspaceid.Valid(pod) {
		return ErrBound
	}
	bound, err := s.BoundPod(name)
	if err != nil || bound != "" && bound != pod {
		return ErrBound
	}
	slot := filepath.Join(s.slots, pod)
	info, err := os.Lstat(slot)
	hasSlot := err == nil
	if hasSlot {
		if !ownedDirectory(info, s.uid, s.gid) {
			return ErrBound
		}
	} else if !errors.Is(err, os.ErrNotExist) || bound != "" {
		return ErrBound
	}

	// Do not release a slot containing anything besides this session.
	atSource := false
	if hasSlot {
		entries, err := os.ReadDir(slot)
		if err != nil || len(entries) > 1 || len(entries) == 1 && entries[0].Name() != name {
			return ErrBound
		}
		atSource = len(entries) == 1
	}
	dest := filepath.Join(s.workspaces, name)
	if atSource {
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) || bound != pod {
			return ErrBound
		}
		current, err := s.SessionInode(name, pod)
		if err != nil || current != inode {
			return ErrBound
		}
		return nil
	}
	if _, err := os.Lstat(filepath.Join(slot, name)); !errors.Is(err, os.ErrNotExist) {
		return ErrBound
	}
	info, err = os.Lstat(dest)
	if err != nil || !ownedDirectory(info, s.uid, s.gid) || info.Sys().(*syscall.Stat_t).Ino != inode {
		return ErrBound
	}
	// A prior sync could have failed after the rename or binding removal.
	// Finish those durability barriers before Retire retries its cleanup.
	if err := s.syncDirectory(s.workspaces); err != nil {
		return err
	}
	if hasSlot {
		if err := s.syncDirectory(slot); err != nil {
			return err
		}
	}
	if bound == "" {
		return s.syncDirectory(s.bindings)
	}
	return nil
}
