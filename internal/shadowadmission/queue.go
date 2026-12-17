package shadowadmission

import (
	"errors"
	"slices"
)

var ErrHeld = errors.New("admission evidence incomplete or work held")

// Resources charge only incremental disk. Reattaching an already accounted
// volume still needs an attachment slot. Pool names scope compatible topology.
type Resources struct {
	Units, Attachments int
	NewDisk            int64
}

func (r Resources) valid() bool {
	return r.Units > 0 && r.Attachments >= 0 && r.NewDisk >= 0
}

func (r Resources) fits(free Resources) bool {
	return r.Units <= free.Units && r.Attachments <= free.Attachments && r.NewDisk <= free.NewDisk
}

// Placement is the complete compatibility key. Siblings can share capacity,
// never authorization, an action identity or an execution receipt.
type Placement struct {
	Target
	Pool, Profile, Isolation, Worktree string
	Privileged                         bool
	Cost                               Resources
}

type Principal struct{ Host, Project, Consumer string }

// Request holds opaque references only. The authenticated host supplies the
// consumer, original transition, action digest and approved revision.
type Request struct {
	Principal
	Placement
	ID, Run, Transition, Action, Revision string
	Generation, Expires                   int64
	Returning                             bool
}

func (r Request) valid() bool {
	return present(r.Host, r.Project, r.Consumer, r.ID, r.Run, r.Transition, r.Action, r.Revision,
		r.WorkspaceID, r.OwnerID, r.RouteID, r.Pool, r.Profile, r.Isolation, r.Worktree) &&
		positive(r.Generation) && positive(r.OwnerGeneration) && positive(r.RouteGeneration) &&
		positive(r.Expires) && r.Cost.valid() &&
		((r.Returning && present(r.SessionID, r.CycleID, r.CheckpointID)) ||
			(!r.Returning && r.SessionID == "" && r.CycleID == "" && r.CheckpointID == ""))
}

type Capabilities struct {
	Version, Authorities                                                    int
	ValidUntil                                                              int64
	Barrier, ConditionalClose, ExactSession, PreservationVerified, Receipts bool
}

func (c Capabilities) allows(now int64) bool {
	return c.Version == 1 && c.Authorities == 1 && now < c.ValidUntil &&
		c.Barrier && c.ConditionalClose && c.ExactSession && c.PreservationVerified && c.Receipts
}

// Snapshot is a fresh, consistent read under a hypothetical host barrier.
// No status label, idle timeout or event stands in for these proofs.
type Snapshot struct {
	Current                                                                               Request
	Host, Gateway, Provider                                                               Capabilities
	Priority                                                                              int
	ProviderTerm, Revision                                                                int64
	BarrierID                                                                             string
	StorageCostVerified, ActivityClear, Continuous, Authorized, Approved, InLimits, Ready bool
	Paused, Gated, Terminal, Canceled, SafetyStopped                                      bool
	ReturnRequested, ParkVerified, CheckpointVerified, SessionVerified                    bool
}

// Authority must serialize its frozen view with the entire queue operation.
// Lookup is a read of storage's authoritative envelope for this exact handoff.
// Neither method can bind, dispatch or retry. Unavailable evidence vetoes use.
type Authority interface {
	Observe(Request) (Snapshot, error)
	Lookup(ReturnRequested) ([]byte, error)
}

func (v Snapshot) eligible(r Request, now int64) bool {
	return v.Current == r && now < r.Expires && v.Priority >= 0 && v.Priority <= 2 &&
		v.Host.allows(now) && v.Gateway.allows(now) && v.Provider.allows(now) &&
		v.StorageCostVerified && v.ActivityClear && v.Continuous && v.Authorized && v.Approved && v.InLimits && v.Ready &&
		!v.Paused && !v.Gated && !v.Terminal && !v.Canceled && !v.SafetyStopped &&
		v.ReturnRequested == r.Returning && positive(v.ProviderTerm) && positive(v.Revision) &&
		present(v.BarrierID) && (v.ParkVerified == r.Returning) && (!r.Returning || v.CheckpointVerified && v.SessionVerified)
}

type entry struct {
	Request
	Eligible               int64
	Sequence               uint64
	Withdrawn              bool
	ReservationID          string
	LastTerm, LastRevision int64
}

// Reservation is a conditional charge. Only the successful Reserve caller
// receives a new ReturnRequested handoff. Recovery uses lookup exclusively.
type Reservation struct {
	ID, RequestID string
	Restore       *ReturnRequested
}

type allocation struct {
	Reservation
	Proof             *Receipt
	Committed, Closed bool
}

func (s *state) tick(now int64) error {
	if now < s.Now || now > 1<<53-1 {
		return ErrFenced
	}
	s.Now = now
	return nil
}

// Retain the last authoritative fence so a delayed observation cannot
// resurrect an older reservation after provider failover.
func (s *state) current(e *entry, v Snapshot) bool {
	if !v.Host.allows(s.Now) || !v.Gateway.allows(s.Now) || !v.Provider.allows(s.Now) ||
		!positive(v.ProviderTerm) || !positive(v.Revision) ||
		v.ProviderTerm < e.LastTerm || (v.ProviderTerm == e.LastTerm && v.Revision < e.LastRevision) {
		return false
	}
	if e.Returning && v.Current.WorkspaceID == e.WorkspaceID && v.Current.CycleID == e.CycleID && !v.Continuous {
		// A confirmed gap cannot be repaired by resealing this cycle.
		s.InvalidCycles[e.CycleID] = true
		return false
	}
	if v.Current.WorkspaceID == e.WorkspaceID && (v.Current.OwnerGeneration > e.OwnerGeneration ||
		v.Current.RouteGeneration > e.RouteGeneration) {
		e.Withdrawn = true
		return false
	}
	if v.Current != e.Request {
		return false
	}
	e.LastTerm, e.LastRevision = v.ProviderTerm, v.Revision
	if v.Canceled || v.Terminal || v.SafetyStopped {
		e.Withdrawn = true
	}
	return true
}

func (s *state) observe(e *entry, a Authority) (Snapshot, bool) {
	if a == nil || e.Withdrawn || s.InvalidCycles[e.CycleID] {
		return Snapshot{}, false
	}
	v, err := a.Observe(e.Request)
	if err != nil {
		return Snapshot{}, false
	}
	return v, s.current(e, v) && v.eligible(e.Request, s.Now)
}

func (s *state) conflicts(r Request) bool {
	for _, old := range s.Entries {
		if old.Principal == r.Principal && old.Run == r.Run && old.Transition == r.Transition {
			return true
		}
		if r.Returning && old.CycleID == r.CycleID &&
			(old.Placement != r.Placement || old.Host != r.Host || old.Project != r.Project) {
			return true
		}
	}
	return false
}

// Enqueue is idempotent on identical retries. Ineligible work never gains
// age from a gate notification or a duplicate submission.
func (q *Queue) Enqueue(now int64, caller Principal, r Request, a Authority) error {
	var held bool
	err := q.transaction(func(s *state) error {
		if err := s.tick(now); err != nil {
			return err
		}
		if caller != r.Principal || !r.valid() || s.Pools[r.Pool] == nil {
			return ErrInvalid
		}
		if s.InvalidCycles[r.CycleID] {
			return ErrConflict
		}
		if old := s.Entries[r.ID]; old != nil {
			if old.Request != r || old.Withdrawn {
				return ErrConflict
			}
			return nil
		}
		if s.conflicts(r) {
			return ErrConflict
		}
		e := &entry{Request: r, Eligible: now}
		if _, ok := s.observe(e, a); !ok {
			if e.Withdrawn {
				s.Entries[r.ID] = e
			}
			held = true
			return nil
		}
		s.Sequence++
		e.Sequence = s.Sequence
		s.Entries[r.ID] = e
		return nil
	})
	if err == nil && held {
		return ErrHeld
	}
	return err
}

// Withdraw is scoped to an exact immutable demand, including its generation.
// An outstanding reservation remains charged until authoritative reconciliation.
func (q *Queue) Withdraw(caller Principal, r Request) error {
	return q.transaction(func(s *state) error {
		e := s.Entries[r.ID]
		if e == nil && caller == r.Principal && r.valid() && s.Pools[r.Pool] != nil && !s.conflicts(r) {
			// Cancellation can win before the first demand reaches the journal.
			s.Entries[r.ID] = &entry{Request: r, Withdrawn: true}
			return nil
		}
		if caller != r.Principal || e == nil || e.Request != r {
			return ErrConflict
		}
		e.Withdrawn = true
		return nil
	})
}

// Demand records uncontrolled activity. It permanently invalidates the cycle,
// even if the notification arrived before the original request.
func (q *Queue) Demand(cycleID string) error {
	if !present(cycleID) {
		return ErrInvalid
	}
	return q.transaction(func(s *state) error { s.InvalidCycles[cycleID] = true; return nil })
}

// Pending enumerates unresolved physical charges after a restart or event gap.
// These IDs are for reconciliation only, never for resubmission.
func (q *Queue) Pending() ([]string, error) {
	var ids []string
	err := q.inspect(func(s *state) error {
		for id, c := range s.Reservations {
			if !c.Closed && !c.Committed {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// Status is historical. It lets the original consumer recover a lost
// reservation or grant acknowledgment by request identity without replay.
type Status struct {
	Sequence                                  uint64
	Eligible                                  int64
	ReservationID                             string
	Withdrawn, Invalidated, Committed, Closed bool
}

func (q *Queue) Status(caller Principal, r Request) (Status, error) {
	var out Status
	err := q.inspect(func(s *state) error {
		e := s.Entries[r.ID]
		if e == nil || r.Principal != caller || e.Request != r {
			return ErrConflict
		}
		out = Status{Sequence: e.Sequence, Eligible: e.Eligible, ReservationID: e.ReservationID,
			Withdrawn: e.Withdrawn, Invalidated: s.InvalidCycles[r.CycleID]}
		if c := s.Reservations[e.ReservationID]; c != nil {
			out.Committed, out.Closed = c.Committed, c.Closed
		}
		return nil
	})
	return out, err
}
