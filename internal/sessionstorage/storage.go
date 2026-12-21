// Package sessionstorage implements the shared PVC layout used by both controller runtimes.
package sessionstorage

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
	"os"
	"path/filepath"

	"slices"
	"strings"
	"sync"
	"syscall"
)

const (
	Volume        = "session-storage"
	Root          = "/sessions"
	Mount         = "/var/run/paseo-sessions"
	Finalizer     = "paseo.dev/session-writer"
	ControllerUID = 10001
)

type Mapping struct {
	Harness   string
	ConfigDir string
	Directory string
}

func child(parent, name string) (string, error) {
	if !workspaceid.Valid(name) {
		return "", errors.New("invalid session storage identity")
	}
	return filepath.Join(parent, name), nil
}

func SlotSubPath(name string) (string, error) {
	return child("data/slots", name)
}

type DirectorySync string

const (
	SyncDirectory DirectorySync = "fsync"
	SyncNFSExport DirectorySync = "nfs-sync-export"
)

// MountSyncMode validates the exact mount point against /proc/self/mountinfo.
func MountSyncMode(mountinfo, path string, nfsSyncExport bool) (DirectorySync, error) {
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		separator := slices.Index(fields, "-")
		if separator < 6 || len(fields) <= separator+3 || fields[4] != path {
			continue
		}
		if !nfsSyncExport {
			return SyncDirectory, nil
		}
		if kind := fields[separator+1]; kind != "nfs" && kind != "nfs4" {
			return "", fmt.Errorf("sessionStorage.nfsSyncExport requires an NFS mount, got %s", kind)
		}
		for _, option := range strings.Split(fields[5]+","+fields[separator+3], ",") {
			if option == "soft" || option == "softerr" {
				return "", errors.New("sessionStorage.nfsSyncExport requires a hard NFS mount")
			}
		}
		return SyncNFSExport, nil
	}
	return "", errors.New("mount the durable session PVC before starting the controller")
}

type Store struct {
	root, slots, workspaces, bindings string
	uid, gid                          uint32
	mode                              DirectorySync
	mu                                sync.Mutex
	creating                          map[string]bool
}

func Open(root string, uid, gid uint32, mode DirectorySync) (*Store, error) {
	if mode != SyncDirectory && mode != SyncNFSExport {
		return nil, errors.New("unknown session storage sync mode")
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !ownedDirectory(info, uid, gid) || fileMode(info.Mode()) != os.ModeSetgid|0700 {
		return nil, errors.New("the session PVC data directory must belong to the controller UID and workspace GID, with mode 2700")
	}
	return &Store{
		root: root, slots: filepath.Join(root, "slots"),
		workspaces: filepath.Join(root, "workspaces"), bindings: filepath.Join(root, "bindings"),
		uid: uid, gid: gid, mode: mode, creating: make(map[string]bool),
	}, nil
}

func fileMode(mode os.FileMode) os.FileMode {
	return mode & (os.ModePerm | os.ModeSetgid | os.ModeSetuid | os.ModeSticky)
}

func ownedDirectory(info os.FileInfo, uid, gid uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.IsDir() && ok && stat.Uid == uid && stat.Gid == gid
}

func (s *Store) ensureDirectory(path string, mode os.FileMode) error {
	if err := os.Mkdir(path, mode); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !ownedDirectory(info, s.uid, s.gid) {
		return errors.New("expected a controller-owned session storage directory with the workspace GID")
	}
	if fileMode(info.Mode()) != mode {
		return os.Chmod(path, mode)
	}
	return nil
}

func (s *Store) syncDirectory(path string) error {
	if s.mode == SyncNFSExport {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// Initialize creates the layout after leadership has been acquired.
func (s *Store) Initialize() error {
	for _, dir := range []string{s.slots, s.workspaces, s.bindings} {
		if err := s.ensureDirectory(dir, os.ModeSetgid|0700); err != nil {
			return err
		}
		if err := s.syncDirectory(dir); err != nil {
			return err
		}
	}
	return s.syncDirectory(s.root)
}

func (s *Store) BoundPod(name string) (string, error) {
	path, err := child(s.bindings, name)
	if err != nil {
		return "", err
	}
	pod, err := os.Readlink(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !workspaceid.Valid(pod) {
		return "", errors.New("invalid session storage binding")
	}
	return pod, nil
}

var ErrBound = errors.New("session storage is still bound to a previous workspace pod")

func (s *Store) RequireUnbound(name string) error {
	pod, err := s.BoundPod(name)
	if err != nil {
		return err
	}
	if pod != "" {
		return ErrBound
	}
	return nil
}

func (s *Store) PrepareSlot(name string) error {
	path, err := child(s.slots, name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.creating[name] = true
	s.mu.Unlock()
	if err := s.ensureDirectory(path, os.ModeSetgid|0710); err != nil {
		return err
	}
	return s.syncDirectory(s.slots)
}

func (s *Store) Created(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.creating, name)
}

func (s *Store) IsCreating(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creating[name]
}

func directoryExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New("expected a session storage directory")
	}
	return true, nil
}

func (s *Store) move(source, target string) error {
	exists, err := directoryExists(target)
	if err != nil {
		return err
	}
	if exists {
		return errors.New("session storage already has a destination for this workspace")
	}
	if err := os.Rename(source, target); err != nil {
		return err
	}
	if err := s.syncDirectory(filepath.Dir(target)); err != nil {
		return err
	}
	return s.syncDirectory(filepath.Dir(source))
}

func (s *Store) prepareWorkspace(path string, mappings []Mapping) error {
	if err := s.ensureDirectory(path, os.ModeSetgid|0710); err != nil {
		return err
	}
	for _, mapping := range mappings {
		if !mapping.valid() {
			return errors.New("invalid session storage mapping")
		}
		harness := filepath.Join(path, mapping.Harness)
		if err := s.ensureDirectory(harness, os.ModeSetgid|0710); err != nil {
			return err
		}
		if err := s.ensureDirectory(filepath.Join(harness, mapping.Directory), os.ModeSetgid|0770); err != nil {
			return err
		}
		if err := s.syncDirectory(harness); err != nil {
			return err
		}
	}
	if err := s.syncDirectory(path); err != nil {
		return err
	}
	return s.syncDirectory(s.workspaces)
}

// Activate and Retire require caller-side leadership and workspace serialization.
func (s *Store) Activate(pod, name string, mappings []Mapping) error {
	slot, err := child(s.slots, pod)
	if err != nil {
		return err
	}
	workspace, err := child(s.workspaces, name)
	if err != nil {
		return err
	}
	target := filepath.Join(slot, name)
	active, err := s.BoundPod(name)
	if err != nil {
		return err
	}
	if active != "" && active != pod {
		return ErrBound
	}
	exists, err := directoryExists(slot)
	if err != nil {
		return err
	}
	if !exists {
		return errors.New("session storage has no slot for this workspace pod")
	}
	// The durable binding precedes the state move, including retry after interruption.
	if active == "" {
		if err := os.Symlink(pod, filepath.Join(s.bindings, name)); err != nil {
			return err
		}
	}
	if err := s.syncDirectory(s.bindings); err != nil {
		return err
	}
	exists, err = directoryExists(target)
	if err != nil {
		return err
	}
	if exists {
		if err := s.syncDirectory(slot); err != nil {
			return err
		}
		return s.syncDirectory(s.workspaces)
	}
	if err := s.prepareWorkspace(workspace, mappings); err != nil {
		return err
	}
	return s.move(workspace, target)
}

func (s *Store) Retire(pod, name string) error {
	slot, err := child(s.slots, pod)
	if err != nil {
		return err
	}
	if name != "" {
		workspace, err := child(s.workspaces, name)
		if err != nil {
			return err
		}
		source := filepath.Join(slot, name)
		exists, err := directoryExists(source)
		if err != nil {
			return err
		}
		if exists {
			if err := s.move(source, workspace); err != nil {
				return err
			}
		}
	}
	if err := s.syncDirectory(s.workspaces); err != nil {
		return err
	}
	if name != "" {
		bound, err := s.BoundPod(name)
		if err != nil {
			return err
		}
		if bound == pod {
			if err := os.Remove(filepath.Join(s.bindings, name)); err != nil {
				return err
			}
			if err := s.syncDirectory(s.bindings); err != nil {
				return err
			}
		}
	}
	// rmdir never unlinks a non-directory or removes a slot that still has data.
	if err := syscall.Rmdir(slot); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.syncDirectory(s.slots)
}

func (s *Store) UnboundOrphans(live map[string]bool) ([]string, error) {
	bindings, err := os.ReadDir(s.bindings)
	if err != nil {
		return nil, err
	}
	bound := make(map[string]bool)
	for _, entry := range bindings {
		name := entry.Name()
		if !workspaceid.Valid(name) {
			continue
		}
		pod, err := s.BoundPod(name)
		if err != nil {
			return nil, err
		}
		bound[pod] = true
	}
	slots, err := os.ReadDir(s.slots)
	if err != nil {
		return nil, err
	}
	var orphans []string
	for _, entry := range slots {
		name := entry.Name()
		if workspaceid.Valid(name) && !bound[name] && !live[name] && !s.IsCreating(name) {
			orphans = append(orphans, name)
		}
	}
	return orphans, nil
}

func (s *Store) LoadHandoff() (json.RawMessage, error) {
	data, err := os.ReadFile(filepath.Join(s.root, "rolling-replacement.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !json.Valid(data) {
		return nil, errors.New("invalid rolling replacement record")
	}
	return json.RawMessage(data), nil
}

func (s *Store) SaveHandoff(item any) error {
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	path := filepath.Join(s.root, "rolling-replacement.tmp")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(path, filepath.Join(s.root, "rolling-replacement.json")); err != nil {
		return err
	}
	return s.syncDirectory(s.root)
}

func (s *Store) ClearHandoff() error {
	if err := os.Remove(filepath.Join(s.root, "rolling-replacement.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.syncDirectory(s.root)
}

// HasWorkspace also recognizes retired sessions and parked instances with
// no live pod or binding. Do not initialize a second tree after an upgrade.
func (s *Store) HasWorkspace(name string) (bool, error) {
	path, err := child(s.workspaces, name)
	if err != nil {
		return false, err
	}
	for _, dir := range []string{path, filepath.Join(s.root, "parking-"+name), filepath.Join(s.slots, name)} {
		exists, err := directoryExists(dir)
		if err != nil || exists {
			return exists, err
		}
	}
	return false, nil
}
