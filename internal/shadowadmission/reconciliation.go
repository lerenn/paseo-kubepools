package shadowadmission

import "slices"

// Grant records a single shadow capacity decision. For returning work the
// provision evidence and grant are the same storage receipt. No send right,
// replay, writer start or runtime operation follows from this object.
type Grant struct {
	ReservationID string
	Receipt       *Receipt
}

func (v Snapshot) matches(op ReturnRequested, now int64) bool {
	return v.Host.allows(now) && v.Gateway.allows(now) && v.Provider.allows(now) &&
		v.Continuous && v.ProviderTerm == op.ProviderTerm && v.Revision == op.SnapshotRevision &&
		v.BarrierID == op.BarrierID && v.Current.Target == op.Target
}

func readProof(a Authority, op ReturnRequested) (string, Receipt) {
	data, err := a.Lookup(op)
	if err != nil {
		return "unknown", Receipt{}
	}
	return lookup(data, op)
}

// Fresh charges cannot escape to storage. Expiry or withdrawal can close
// an unused fresh charge, even if all external observations are unavailable.
func (s *state) closeUnusedFresh(c *allocation) bool {
	e := s.Entries[c.RequestID]
	if !c.Committed && c.Restore == nil && (e.Withdrawn || s.Now >= e.Expires) {
		c.Closed = true
		return true
	}
	return false
}

// Reconcile never asks storage to bind. Unknown results retain the full
// charge. An exact durable absence permanently closes this operation.
// Duplicate confirmations return no new grant and never affect fairness.
func (q *Queue) Reconcile(now int64, id string, a Authority) (*Grant, error) {
	var grant *Grant
	var outcome error
	err := q.transaction(func(s *state) error {
		if err := s.tick(now); err != nil {
			return err
		}
		c := s.Reservations[id]
		if c == nil {
			return ErrInvalid
		}
		if c.Closed {
			return ErrConflict
		}
		e := s.Entries[c.RequestID]
		outcome = ErrHeld
		if s.closeUnusedFresh(c) {
			return nil
		}
		if a == nil {
			return nil
		}
		v, err := a.Observe(e.Request)
		if err != nil {
			return nil
		}
		if !s.current(e, v) {
			return nil
		}
		if c.Restore != nil {
			op := *c.Restore
			if !v.matches(op, now) || v.Current != e.Request {
				return nil
			}
			status, r := readProof(a, op)
			switch status {
			case "absent":
				if !c.Committed && c.Proof == nil {
					c.Closed = true
					s.InvalidCycles[e.CycleID] = true
					outcome = nil
				}
				return nil
			case "bound":
				if c.Proof != nil && *c.Proof != r {
					return nil
				}
				for _, other := range s.Reservations {
					if other != c && other.Proof != nil && other.Proof.ReceiptID == r.ReceiptID {
						return nil
					}
				}
				// Pin the first matching bind even if a concurrent pause or
				// cancellation vetoes the grant. Never forget a possible writer.
				c.Proof = &r
				if !s.covered(e) || len(s.participants(c, a)) == 0 {
					return nil
				}
			default:
				return nil
			}
		} else if !s.covered(e) || !v.eligible(e.Request, now) || e.Withdrawn {
			// A fresh reservation never escapes to a restoration provider.
			if e.Withdrawn && !c.Committed {
				c.Closed = true
			}
			return nil
		}
		outcome = nil
		if c.Committed {
			return nil
		}
		c.Committed = true
		p := s.Pools[e.Pool]
		if e.Returning {
			p.Returns = min(2, p.Returns+1)
		} else {
			p.Returns = 0
		}
		grant = &Grant{ReservationID: id, Receipt: c.Proof}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return grant, outcome
}

// One confirmed physical restoration can serve any eligible sibling. Never
// substitute its identity in the storage request, even if the initiator left.
func (s *state) participants(c *allocation, a Authority) []*entry {
	owner := s.Entries[c.RequestID]
	var ready []*entry
	for _, e := range s.Entries {
		if e.Host != owner.Host || e.Project != owner.Project || e.Placement != owner.Placement {
			continue
		}
		if !e.Returning && e != owner {
			continue
		}
		v, ok := s.observe(e, a)
		if ok && (c.Restore == nil || v.matches(*c.Restore, s.Now)) {
			ready = append(ready, e)
		}
	}
	if s.InvalidCycles[owner.CycleID] {
		ready = nil
	}
	return ready
}

// ReadyEvidence is a point-in-time admission observation. The admission
// leader is independent of the provider term in the original bind receipt.
type ReadyEvidence struct {
	AdmissionTerm uint64
	Receipt       Receipt
}

// ReadyFor checks one complete returning action under the same fence as Ready.
// A compatible sibling keeps the original physical reservation and receipt.
// This read issues no grant or delivery right. The host must authenticate the
// action and hold its barrier through each conditional claim or send, including
// a fresh check at that boundary. The local queue lock ends before return.
func (q *Queue) ReadyFor(now int64, reservationID string, action Request, a Authority) (ReadyEvidence, error) {
	_, evidence, err := q.readReady(now, reservationID, a, &action)
	return evidence, err
}

// A logical hold after observing participants must still persist any
// invalidations. Never expose a result if the transaction fails to save.
func (q *Queue) readReady(now int64, id string, a Authority, action *Request) ([]*entry, ReadyEvidence, error) {
	if q == nil || q.leader == 0 {
		return nil, ReadyEvidence{}, ErrFenced
	}
	var evidence ReadyEvidence
	var ready []*entry
	var held bool
	err := q.transaction(func(s *state) error {
		if err := s.tick(now); err != nil {
			return err
		}
		c := s.Reservations[id]
		if c == nil || c.Closed || !c.Committed || a == nil {
			return ErrHeld
		}
		owner := s.Entries[c.RequestID]
		if s.InvalidCycles[owner.CycleID] || !s.covered(owner) {
			return ErrHeld
		}
		ready = s.participants(c, a)
		if c.Restore != nil {
			status, r := readProof(a, *c.Restore)
			if status != "bound" || c.Proof == nil || *c.Proof != r {
				held = true
				return nil
			}
		}
		if action != nil {
			if c.Restore == nil || !action.Returning ||
				!slices.ContainsFunc(ready, func(e *entry) bool { return e.Request == *action }) {
				held = true
				return nil
			}
			evidence = ReadyEvidence{AdmissionTerm: s.Leader, Receipt: *c.Proof}
		}
		return nil
	})
	if err != nil {
		return nil, ReadyEvidence{}, err
	}
	if held {
		return nil, ReadyEvidence{}, ErrHeld
	}
	return ready, evidence, nil
}

// Ready returns a read-only ordered view of compatible intents. Recheck
// each participant independently and require fresh proof of the same
// committed writer on every read. The consumer owns all effect receipts.
func (q *Queue) Ready(now int64, id string, a Authority) ([]Request, error) {
	ready, _, err := q.readReady(now, id, a, nil)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(ready, func(a, b *entry) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		return 0
	})
	var out []Request
	for _, e := range ready {
		out = append(out, e.Request)
	}
	return out, nil
}

// Accounting is an independent, authoritative observation that the exact
// simulated occupancy has ended. A timeout, withdrawal or missing receipt
// cannot establish it. This interface cannot release an actual resource.
type Accounting interface {
	Ended(Reservation, Grant) bool
}

func (q *Queue) Finish(id string, accounting Accounting) error {
	return q.transaction(func(s *state) error {
		c := s.Reservations[id]
		if c == nil || !c.Committed || c.Closed || accounting == nil {
			return ErrHeld
		}
		reservation := c.Reservation
		g := Grant{ReservationID: id}
		if c.Proof != nil {
			r := *c.Proof
			op := *c.Restore
			reservation.Restore = &op
			g.Receipt = &r
		}
		if !accounting.Ended(reservation, g) {
			return ErrHeld
		}
		// Finishing compute says nothing about the retained disk footprint.
		e := s.Entries[c.RequestID]
		p := s.Pools[e.Pool]
		p.Unspent -= e.Cost.NewDisk
		p.SpentSinceInventory += e.Cost.NewDisk
		c.Closed = true
		if c.Restore != nil {
			s.InvalidCycles[c.Restore.CycleID] = true
		}
		return nil
	})
}
