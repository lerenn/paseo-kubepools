//go:build linux

package shadowstorage

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

var ErrHeld = errors.New("shadow storage held for reconciliation")

// One dedicated fixture root per workspace, shared by every local leader.
// Now is the authoritative monotonic clock of the synthetic host.
type Store struct {
	Root string
	Now  func() uint64
}

type settlement struct {
	Binding  Receipt
	Capacity *CapacityReturn
	Plan     plan
}

type record struct {
	OperationID                     string
	Capacity                        *CapacityReturn
	Plan                            plan
	Cold                            string
	CycleID, Stage                  string
	Current                         Snapshot
	Source, CheckpointID, Candidate string
	LastBoundary                    uint64
	Pending                         *Request
	Receipt                         *Receipt
	History                         []settlement
	Invalid                         bool
}

type envelope struct {
	Data     json.RawMessage
	Checksum Digest
}

// Initialize is only for a new synthetic workspace. Opening an existing
// authority never creates a missing lock, journal or blank session.
func (s Store) Initialize() error {
	if !directory(s.Root) || !directory(filepath.Join(s.Root, "source")) || s.Now == nil {
		return ErrHeld
	}
	root := filepath.Join(s.Root, "journal")
	if err := os.Mkdir(root, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(root, "lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = syncDir(s.Root); err != nil {
		return err
	}
	return s.save(&record{Stage: "resident", Source: "source"})
}

// Compare and commit on a stable lock inode across independent Store handles.
// A successful publication syncs the data and the directory entry. No
// external writer start exists alongside the durable binding.
func (s Store) locked(fn func(*record) error) error {
	if s.Now == nil {
		return ErrHeld
	}
	root := filepath.Join(s.Root, "journal")
	f, err := os.OpenFile(filepath.Join(root, "lock"), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	// Settle a possible rename whose acknowledgement was lost.
	if err = syncDir(root); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(root, "state"))
	if err != nil {
		return err
	}
	var e envelope
	var r record
	if json.Unmarshal(b, &e) != nil || sha256.Sum256(e.Data) != e.Checksum || json.Unmarshal(e.Data, &r) != nil ||
		(r.Source != "source" && !image(r.Source)) {
		return ErrHeld
	}
	return fn(&r)
}

func (s Store) save(r *record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	root := filepath.Join(s.Root, "journal")
	f, err := os.CreateTemp(root, "update-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(envelope{data, sha256.Sum256(data)})
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// A deadline can pass while syncing the temporary journal. Never
	// prevent a safety latch or a tombstone from revoking authority.
	if !r.Invalid && r.Stage != "resident" && r.Stage != "absent" && !r.authorizedAt(s.Now()) {
		return ErrHeld
	}
	if err = os.Rename(f.Name(), filepath.Join(root, "state")); err != nil {
		return err
	}
	return syncDir(root)
}

// Progress is for cold reconciliation only. It never grants a writer.
// Reclaimed is present only after an authoritative cold image commit.
type Progress struct {
	OperationID string
	Capacity    *CapacityReturn
	Cycle       Cycle
	Stage       string
	At          Fence
	Invalid     bool
	Reclaimed   *Accounting
}

func (s Store) Progress() (Progress, error) {
	var p Progress
	err := s.locked(func(r *record) error {
		p = Progress{OperationID: r.OperationID, Capacity: r.Capacity, Cycle: Cycle{r.CycleID, r.CheckpointID}, Stage: r.Stage, At: r.Current.Fence, Invalid: r.Invalid}
		if r.Cold != "" {
			if err := s.checkCold(r); err != nil {
				return err
			}
			a := r.Plan.accounting()
			p.Reclaimed = &a
		}
		return nil
	})
	if err != nil {
		return Progress{}, err
	}
	return p, nil
}
