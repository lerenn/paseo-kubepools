// Package shadowadmission is an offline, single-filesystem admission ledger.
// There is no runtime registration, scheduler loop, writer or execution path.
package shadowadmission

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

var (
	ErrFenced   = errors.New("obsolete admission leader or clock")
	ErrConflict = errors.New("conflicting or consumed identity")
	ErrInvalid  = errors.New("invalid admission record")
)

type pool struct {
	Disk                DiskReport
	Unspent             int64
	SpentSinceInventory int64
	Size                Resources
	Returns             int
}

type state struct {
	Credits          map[string]credit
	Version          int
	Leader, Sequence uint64
	Now              int64
	Pools            map[string]*pool
	Entries          map[string]*entry
	InvalidCycles    map[string]bool
	Reservations     map[string]*allocation
}

// Queue holds only the leadership token. Every operation reloads the durable
// state under the same directory lock, including operations on other handles.
type Queue struct {
	dir    string
	leader uint64
}

// Create exclusively initializes a new private directory. Never initialize
// over an existing directory, including after a missing or corrupt journal.
func Create(dir string, sizes map[string]Resources) error {
	s := state{
		Version: 1, Credits: map[string]credit{}, Pools: map[string]*pool{},
		Entries: map[string]*entry{}, InvalidCycles: map[string]bool{}, Reservations: map[string]*allocation{},
	}
	if len(sizes) == 0 {
		return ErrInvalid
	}
	for name, size := range sizes {
		if !present(name) || !size.valid() {
			return ErrInvalid
		}
		s.Pools[name] = &pool{Size: size}
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer parent.Close()
	if err = parent.Sync(); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return save(d, &s)
}

// Takeover fences every previous handle without changing provider term,
// owner, original eligibility, or any in-flight restoration identity.
func Takeover(dir string) (*Queue, error) {
	q := &Queue{dir: dir}
	err := q.transaction(func(s *state) error {
		if s.Leader == ^uint64(0) {
			return ErrInvalid
		}
		s.Leader++
		q.leader = s.Leader
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q, nil
}

const journal = "admission.snapshot"

func (q *Queue) transaction(f func(*state) error) error {
	return q.locked(true, f)
}

func (q *Queue) inspect(f func(*state) error) error {
	return q.locked(false, f)
}

func (q *Queue) locked(write bool, f func(*state) error) error {
	d, err := os.Open(q.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Lock the directory, never the file replaced by atomic rename.
	if err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(q.dir, journal))
	if err != nil {
		return err
	}
	if len(b) <= sha256.Size {
		return ErrInvalid
	}
	hash := sha256.Sum256(b[sha256.Size:])
	var s state
	if !bytes.Equal(b[:sha256.Size], hash[:]) || json.Unmarshal(b[sha256.Size:], &s) != nil ||
		s.Version != 1 || s.Credits == nil || s.Pools == nil || s.Entries == nil || s.Reservations == nil || s.InvalidCycles == nil {
		return ErrInvalid
	}
	if q.leader != 0 && q.leader != s.Leader {
		return ErrFenced
	}
	if err = f(&s); err != nil {
		return err
	}
	if !write {
		return nil
	}
	return save(d, &s)
}

func save(d *os.File, s *state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	f, err := os.CreateTemp(d.Name(), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(digest[:], data...))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(d.Name(), journal)); err != nil {
		return err
	}
	return d.Sync()
}
