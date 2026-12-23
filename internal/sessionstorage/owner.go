package sessionstorage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

// Owner records only the current writer and per-route digest translations.
// No prior Service or DNS name is needed after a completed cutover.
type Owner struct {
	Name, UID, Claim, ClaimUID, Volume, Digest string
	Keys                                       map[string]string
}

var transferDigest = regexp.MustCompile("^[0-9a-f]{64}$")

const ownerFile = "pool-owner.json"
const pending = "pool-transition"

func (s *Store) Owner() (Owner, error) {
	var o Owner
	f, err := os.OpenFile(filepath.Join(s.root, ownerFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || fileMode(info.Mode()) != 0600 || info.Sys().(*syscall.Stat_t).Uid != s.uid {
		return Owner{}, errors.New("expected a controller-owned regular session receipt with mode 0600")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return o, err
	}
	if json.Unmarshal(data, &o) != nil || o.Name == "" || o.UID == "" || o.Claim == "" || o.ClaimUID == "" || o.Volume == "" || o.Keys == nil || !transferDigest.MatchString(o.Digest) {
		return Owner{}, errors.New("invalid session owner")
	}
	canonical, err := json.Marshal(o)
	if err != nil || !bytes.Equal(data, append(canonical, '\n')) {
		return Owner{}, errors.New("noncanonical session owner")
	}
	seen := map[string]bool{}
	for k, v := range o.Keys {
		if !workspaceid.Valid(k) || !workspaceid.Valid(v) || seen[v] {
			return Owner{}, errors.New("invalid workspace key mapping")
		}
		seen[v] = true
	}
	return o, nil
}

func (s *Store) CheckOwner(name, uid string, required bool) (Owner, error) {
	if _, err := os.Lstat(filepath.Join(s.root, pending)); !errors.Is(err, os.ErrNotExist) {
		return Owner{}, errors.New("controller transition incomplete")
	}
	o, err := s.Owner()
	if err != nil {
		return Owner{}, err
	}
	if (required || o.Name != "") && (o.Name != name || o.UID != uid) {
		return Owner{}, errors.New("session owner does not match the controller Service")
	}
	return o, nil
}

// CheckInstanceKeys runs before admitting a writer. Never ignore an older
// directory and create a second session for the same logical workspace.
func (s *Store) CheckInstanceKeys() error {
	for _, dir := range []string{s.root, s.workspaces, s.slots, s.bindings} {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) && dir != s.root {
			continue
		} // Fresh volume.
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if dir == s.root {
				var journal bool
				name, journal = strings.CutPrefix(name, "parking-")
				if !journal {
					continue
				}
			}
			if !workspaceid.Valid(name) {
				return errors.New("incompatible session key: keep this volume stopped and use the matching controller version")
			}
			if dir == s.bindings {
				if _, err := s.BoundPod(name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// DrainedKeys requires positive, complete inventory including a missing handoff.
func (s *Store) DrainedKeys() (map[string]bool, error) {
	for _, dir := range []string{s.slots, s.bindings} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			return nil, errors.New("session storage must have zero slots and bindings")
		}
	}
	if item, err := s.LoadHandoff(); err != nil || len(item) != 0 {
		return nil, errors.New("finish the active handoff first")
	}
	keys, err := s.ParkingKeys()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.workspaces)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !workspaceid.Valid(entry.Name()) || !entry.IsDir() {
			return nil, errors.New("invalid session entry")
		}
		keys[entry.Name()] = true
	}
	return keys, nil
}

// ParkingKeys lists journal directories independently of writer state.
func (s *Store) ParkingKeys() (map[string]bool, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), "parking-")
		if !ok {
			continue
		}
		if !workspaceid.Valid(name) || !entry.IsDir() {
			return nil, errors.New("invalid session entry")
		}
		keys[name] = true
	}
	return keys, nil
}

// PendingTransfer distinguishes a clean store from a malformed interlock.
func (s *Store) PendingTransfer() (string, error) {
	digest, err := os.Readlink(filepath.Join(s.root, pending))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !transferDigest.MatchString(digest) {
		return "", errors.New("invalid controller transition")
	}
	return digest, nil
}

// BeginTransfer must be durable before either offline writer changes state.
func (s *Store) BeginTransfer(plan string) error {
	if !transferDigest.MatchString(plan) {
		return errors.New("invalid transfer digest")
	}
	if err := os.Symlink(plan, filepath.Join(s.root, pending)); err != nil {
		if prior, e := s.PendingTransfer(); e != nil || prior != plan {
			return errors.New("another controller transfer is pending")
		}
	}
	return s.syncDirectory(s.root)
}

// CommitOwner replaces the receipt last. An interrupted rename may already
// have succeeded. The caller must independently verify it before unlocking.
func (s *Store) CommitOwner(owner Owner) error {
	if digest, err := s.PendingTransfer(); err != nil || digest == "" || digest != owner.Digest {
		return errors.New("missing or changed pending transfer")
	}
	f, err := os.CreateTemp(s.root, ".owner-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = errors.Join(json.NewEncoder(f).Encode(owner), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(s.root, ownerFile))
}

// FinishTransfer is also the only path for a retry after the rename. Never
// reconstruct a marker or repair destination data during that retry.
func (s *Store) FinishTransfer(owner Owner, marker string, verify func() error) error {
	return s.finishTransfer(owner, marker, verify, s.syncDirectory, os.Remove)
}

func (s *Store) finishTransfer(owner Owner, marker string, verify func() error, syncDir, unlink func(string) error) error {
	if err := syncDir(s.root); err != nil {
		return err
	}
	if err := verify(); err != nil {
		return err
	}
	got, err := s.Owner()
	if err != nil || got.Name != owner.Name || got.UID != owner.UID || got.Claim != owner.Claim ||
		got.ClaimUID != owner.ClaimUID || got.Volume != owner.Volume || !maps.Equal(got.Keys, owner.Keys) ||
		got.Digest == "" || got.Digest != owner.Digest {
		return errors.New("destination receipt mismatch")
	}
	if digest, err := s.PendingTransfer(); err != nil || digest != marker || marker != "" && marker != owner.Digest {
		return errors.New("transfer interlock changed")
	}
	if marker != "" {
		if err := unlink(filepath.Join(s.root, pending)); err != nil {
			return err
		}
	}
	// The unlink may have succeeded before an interrupted final directory sync.
	return syncDir(s.root)
}
