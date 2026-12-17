//go:build linux

package shadowstorage

import (
	"crypto/rand"
	"maps"
	"path/filepath"
	"reflect"
)

const Version = "sandbox.restore.v1"

type Request struct {
	Subject
	Fence
	CycleID       string `json:"cycleId"`
	CheckpointID  string `json:"checkpointId"`
	RequestID     string `json:"requestId"`
	ReservationID string `json:"reservationId"`
}

type Receipt struct {
	Version   string `json:"version"`
	ReceiptID string `json:"receiptId"`
	Request
	WriterID string `json:"writerId"`
}

type Result struct {
	Status  string   `json:"status"`
	Receipt *Receipt `json:"receipt,omitempty"`
}

type Cycle struct {
	ID, CheckpointID string
}

// Seal captures the whole fixture. A later cycle requires explicit settlement
// of the previous writer, a different barrier and fresh independent evidence.
func (s Store) Seal(o Snapshot, settled *Receipt) (Cycle, error) {
	var cycle Cycle
	err := s.locked(func(r *record) error {
		if r.Invalid || !o.valid(s.Now()) || !o.canPark() {
			return ErrHeld
		}
		switch r.Stage {
		case "resident":
			if settled != nil {
				return ErrHeld
			}
		case "bound":
			old := r.Current
			if settled == nil || !old.valid(s.Now()) || !r.sameClaims(o) || r.Receipt == nil || *settled != *r.Receipt || o.PodID != settled.WriterID ||
				o.WorkspaceID != old.WorkspaceID || o.OwnerID != old.OwnerID || o.OwnerGeneration != old.OwnerGeneration ||
				o.RouteID != old.RouteID || o.RouteGeneration < old.RouteGeneration || !o.Native.sameSession(old.Native) ||
				o.BarrierID == old.BarrierID || o.ProviderTerm < old.ProviderTerm || o.SnapshotRevision <= old.SnapshotRevision {
				return ErrHeld
			}
			r.History = append(r.History, settlement{*settled, r.Capacity, r.Plan})
			r.Source = r.Candidate
		default:
			return ErrHeld
		}
		checkpoint, err := cloneTree(s.Root, filepath.Join(s.Root, r.Source), o)
		if err != nil {
			return err
		}
		if !o.valid(s.Now()) {
			return ErrHeld
		}
		*r = record{Stage: "sealed", CycleID: rand.Text(), Current: o, CheckpointID: checkpoint,
			Source: r.Source, LastBoundary: o.SnapshotRevision, History: r.History}
		r.Plan, err = s.makePlan(r)
		if err != nil {
			return err
		}
		if !o.valid(s.Now()) {
			return ErrHeld
		}
		if err = s.save(r); err != nil {
			return err
		}
		cycle = Cycle{r.CycleID, checkpoint}
		return nil
	})
	return cycle, err
}

func (s Store) invalidate(r *record) error {
	r.Invalid = true
	return s.save(r)
}

// Demand records an uncontrolled arrival. The host retains the pending input.
// Returning on a legitimate reservation must never clear this latch.
func (s Store) Demand(cycleID string) error {
	return s.locked(func(r *record) error {
		if cycleID == "" || cycleID != r.CycleID {
			return ErrHeld
		}
		return s.invalidate(r)
	})
}

// Observe is the single authoritative host publication path. The host
// serializes changes with this journal and includes proof of uninterrupted
// admission, even across a leadership change. Gaps permanently fence the cycle.
func (s Store) Observe(cycleID string, o Snapshot) error {
	return s.locked(func(r *record) error {
		old := r.Current
		if cycleID == "" || r.CycleID != cycleID || r.Invalid || o.ProviderTerm < old.ProviderTerm ||
			(o.ProviderTerm == old.ProviderTerm && o.SnapshotRevision < old.SnapshotRevision) {
			return ErrHeld
		}
		safe := o.SnapshotRevision >= old.SnapshotRevision && old.valid(s.Now()) && o.valid(s.Now()) && o.Subject == old.Subject && o.PodID == old.PodID &&
			reflect.DeepEqual(old.Rebuild, o.Rebuild) && o.Native == old.Native && o.Profile == old.Profile && maps.Equal(o.Volumes, old.Volumes) &&
			maps.Equal(o.Mounts, old.Mounts) && maps.Equal(o.Fingerprints, old.Fingerprints)
		if o.Fence == old.Fence {
			if safe && reflect.DeepEqual(o, old) {
				return nil
			}
			safe = false
		}
		switch r.Stage {
		case "sealed":
			safe = safe && o.canPark()
		case "retiring":
			safe = safe && o.retired() && o.Return == (Reservation{}) && o.State == old.State
		case "parked":
			safe = safe && o.retired() && (o.State == old.State || o.State == "runnable") &&
				(old.Return == (Reservation{}) || o.Return == old.Return)
		default:
			// A pending operation or binding is tied to one immutable snapshot.
			safe = false
		}
		if !safe {
			if err := s.invalidate(r); err != nil {
				return err
			}
			return ErrHeld
		}
		r.Current = o
		return s.save(r)
	})
}

func (s Store) intact(r *record, candidate bool) error {
	if !image(r.CheckpointID) || r.Plan.CycleID != r.CycleID || r.Plan.CheckpointID != r.CheckpointID {
		return ErrHeld
	}
	for _, name := range []string{r.Source, r.CheckpointID} {
		if err := checkTree(filepath.Join(s.Root, name), r.Current); err != nil {
			return err
		}
	}
	if r.Cold != "" {
		if err := s.checkCold(r); err != nil {
			return err
		}
	}
	if err := s.checkInputs(r); err != nil {
		return err
	}
	if candidate {
		if !image(r.Candidate) {
			return ErrHeld
		}
		if err := checkTree(filepath.Join(s.Root, r.Candidate), r.Current); err != nil {
			return err
		}
	}
	if !r.authorizedAt(s.Now()) {
		return ErrHeld
	}
	return nil
}

// Retire records intent only. Park requires a separate fresh observation
// proving disappearance, session retirement and detach of every original UID.
func (s Store) Retire(c Cycle, at Fence) error { return s.transition(c, at, "sealed", "retiring") }
func (s Store) Park(c Cycle, at Fence) error   { return s.transition(c, at, "retiring", "parked") }

func (s Store) transition(c Cycle, at Fence, from, to string) error {
	return s.locked(func(r *record) error {
		o := r.Current
		if r.Invalid || r.Stage != from || c.ID != r.CycleID || c.CheckpointID != r.CheckpointID ||
			at != o.Fence || at.SnapshotRevision <= r.LastBoundary ||
			(from == "sealed" && !o.canPark()) || (from == "retiring" && !o.retired()) {
			return ErrHeld
		}
		if err := s.intact(r, false); err != nil {
			return err
		}
		r.Stage, r.LastBoundary = to, at.SnapshotRevision
		return s.save(r)
	})
}

func (r *record) matches(q Request, now uint64) bool {
	o := r.Current
	a := o.Return
	return !r.Invalid && o.valid(now) && o.retired() && o.State == "runnable" && a.Authorized && a.HoldsCleared &&
		ids(a.RequestID, a.ReservationID, a.Candidate) && a.Action != (Digest{}) && a.Candidate != o.PodID &&
		q.Subject == o.Subject && q.Fence == o.Fence && q.CycleID == r.CycleID && q.CheckpointID == r.CheckpointID &&
		q.RequestID == a.RequestID && q.ReservationID == a.ReservationID && q.SnapshotRevision > r.LastBoundary
}

// ReturnRequested persists one conditional reservation, never a writer.
func (s Store) ReturnRequested(q Request) error {
	return s.locked(func(r *record) error {
		if r.Stage != "parked" || !r.matches(q, s.Now()) || !r.prepared() {
			return ErrHeld
		}
		if err := s.intact(r, false); err != nil {
			return err
		}
		r.Stage, r.Pending = "restoring", &q
		return s.save(r)
	})
}

// Verify copies outside the lock. Barrier loss or leadership change can
// invalidate the cycle during the copy. A claimed build remains unresolved
// until verified. FenceAbsent cannot prove absence while it is in flight.
func (s Store) Verify(q Request) error {
	var snapshot record
	err := s.locked(func(r *record) error {
		if r.Stage != "restoring" || !r.matches(q, s.Now()) {
			return ErrHeld
		}
		// Consume the build right before copying. A crash or failed copy
		// holds this attempt for reconciliation rather than rebuilding.
		r.Stage = "building"
		snapshot = *r
		return s.save(r)
	})
	if err != nil {
		return err
	}
	name, err := s.restore(&snapshot)
	if err != nil {
		return err
	}
	return s.locked(func(r *record) error {
		if r.Stage != "building" || !r.matches(q, s.Now()) {
			return ErrHeld
		}
		r.Candidate = name
		if err := s.intact(r, true); err != nil {
			return err
		}
		r.Stage = "verified"
		return s.save(r)
	})
}

// Bind publishes the sole writer and the receipt in the same commit.
// A lost response is recovered via Lookup, never by binding again.
func (s Store) Bind(q Request) (Receipt, error) {
	var result Receipt
	err := s.locked(func(r *record) error {
		if r.Stage != "verified" || !r.prepared() || !r.matches(q, s.Now()) || r.Pending == nil || *r.Pending != q {
			return ErrHeld
		}
		if err := s.intact(r, true); err != nil {
			return err
		}
		r.Stage = "bound"
		r.Receipt = &Receipt{Version, rand.Text(), q, r.Current.Return.Candidate}
		if err := s.save(r); err != nil {
			return err
		}
		result = *r.Receipt
		return nil
	})
	return result, err
}

// FenceAbsent tombstones this exact unbound operation. Absence of a record
// or an error cannot substitute for this authoritative decision.
func (s Store) FenceAbsent(q Request) error {
	return s.locked(func(r *record) error {
		if !r.matches(q, s.Now()) || r.Receipt != nil {
			return ErrHeld
		}
		switch r.Stage {
		case "parked", "restoring", "verified":
		default:
			return ErrHeld
		}
		r.Stage, r.Pending = "absent", &q
		return s.save(r)
	})
}

func (s Store) Lookup(q Request) Result {
	result := Result{Status: "unknown"}
	err := s.locked(func(r *record) error {
		if !r.matches(q, s.Now()) || r.Pending == nil || *r.Pending != q {
			return ErrHeld
		}
		switch r.Stage {
		case "bound":
			if !r.prepared() || r.Receipt == nil || r.Receipt.Request != q || r.Receipt.Version != Version || !ids(r.Receipt.ReceiptID) ||
				r.Receipt.WriterID != r.Current.Return.Candidate {
				return ErrHeld
			}
			if err := s.intact(r, true); err != nil {
				return err
			}
			result = Result{"bound", r.Receipt}
		case "absent":
			if r.Receipt == nil {
				result.Status = "absent"
			}
		}
		return nil
	})
	if err != nil {
		return Result{Status: "unknown"}
	}
	return result
}
