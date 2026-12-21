package sessionstorage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

// Owner records only the current writer and per-route digest translations.
// No prior Service or DNS name is needed after a completed cutover.
type Owner struct {
	Name, UID, Claim, ClaimUID, Volume string
	Keys                               map[string]string
}

const ownerFile = "pool-owner.json"
const pending = "pool-transition"

func (s *Store) Owner() (Owner, error) {
	var o Owner
	data, err := os.ReadFile(filepath.Join(s.root, ownerFile))
	if errors.Is(err, os.ErrNotExist) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	if json.Unmarshal(data, &o) != nil || o.Name == "" || o.UID == "" || o.Claim == "" || o.ClaimUID == "" || o.Volume == "" || o.Keys == nil {
		return Owner{}, errors.New("invalid session owner")
	}
	seen := map[string]bool{}
	for k, v := range o.Keys {
		if !workspaceid.Valid(k) || !workspaceid.Valid(v) || !strings.HasPrefix(k, workspaceid.Prefix) || !strings.HasPrefix(v, workspaceid.Prefix) || seen[v] {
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

// DrainedKeys requires positive, complete inventory. Never infer retirement
// from a missing Pod or repair a dangling slot, binding or handoff here.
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
	keys := map[string]bool{}
	for _, dir := range []string{s.workspaces, s.root} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if dir == s.root {
				if !strings.HasPrefix(name, "parking-") {
					continue
				}
				name = strings.TrimPrefix(name, "parking-")
			}
			if !workspaceid.Valid(name) || !entry.IsDir() {
				return nil, errors.New("invalid session entry")
			}
			current, old := workspaceid.Pair(name)
			keys[name] = true
			if keys[current] && keys[old] {
				return nil, ErrBound
			}
		}
	}
	return keys, nil
}

// Transfer runs offline after all controllers and the Gateway have stopped.
// A failed write leaves a durable startup interlock. Re-run the same plan.
func (s *Store) Transfer(plan string, owner Owner, update func() error) error {
	path := filepath.Join(s.root, pending)
	if err := os.Symlink(plan, path); err != nil {
		prior, e := os.Readlink(path)
		if e != nil || prior != plan {
			return errors.New("another controller transfer is pending")
		}
	}
	if err := s.syncDirectory(s.root); err != nil {
		return err
	}
	if err := update(); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.root, ".owner-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = errors.Join(json.NewEncoder(f).Encode(owner), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(s.root, ownerFile)); err != nil {
		return err
	}
	if err = s.syncDirectory(s.root); err != nil {
		return err
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	return s.syncDirectory(s.root)
}
