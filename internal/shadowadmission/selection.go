package shadowadmission

// One compatible candidate per workspace can win. The winner's age and
// priority come from the same authorized intent, even with multiple siblings.
type candidate struct {
	e *entry
	v Snapshot
}

func earlier(x, y *entry) bool {
	return x.Eligible < y.Eligible || x.Eligible == y.Eligible && x.Sequence < y.Sequence
}

func pick(waiting []candidate, now int64, limit Resources, streak int) candidate {
	var fresh, back candidate
	best := -1
	for _, c := range waiting {
		e := c.e
		if !e.Cost.fits(limit) {
			continue
		}
		rank := min(2, c.v.Priority+int(min(2, (now-e.Eligible)/4)))
		if rank < best {
			continue
		}
		if rank > best {
			fresh, back, best = candidate{}, candidate{}, rank
		}
		oldest := &fresh
		if e.Returning {
			oldest = &back
		}
		if oldest.e == nil || earlier(e, oldest.e) {
			*oldest = c
		}
	}
	if fresh.e == nil {
		return back
	}
	if back.e == nil || streak >= 2 {
		return fresh
	}
	if now-fresh.e.Eligible < 8 || earlier(back.e, fresh.e) {
		return back
	}
	return fresh
}

func (s *state) candidates(name string, a Authority) ([]candidate, Resources, int) {
	p := s.Pools[name]
	free := p.Size
	free.NewDisk = p.budget(s.Now)
	streak := p.Returns
	busy := map[string]bool{}
	for _, c := range s.Reservations {
		if c.Closed || s.closeUnusedFresh(c) {
			continue
		}
		e := s.Entries[c.RequestID]
		busy[e.WorkspaceID] = true
		if e.Pool == name {
			// Pending returns consume preference provisionally, never the committed counter.
			if !c.Committed && e.Returning {
				streak = min(2, streak+1)
			}
			free.Units -= e.Cost.Units
			free.Attachments -= e.Cost.Attachments
			free.NewDisk = max(0, free.NewDisk-e.Cost.NewDisk)
		}
	}
	var waiting []candidate
	for _, e := range s.Entries {
		if e.Pool != name || busy[e.WorkspaceID] || e.ReservationID != "" || !e.Cost.fits(p.Size) || e.Cost.NewDisk > free.NewDisk {
			continue
		}
		if v, ok := s.observe(e, a); ok {
			waiting = append(waiting, candidate{e, v})
		}
	}
	// An uncontrolled sibling can invalidate a cycle during this scan.
	kept := waiting[:0]
	for _, item := range waiting {
		if !s.InvalidCycles[item.e.CycleID] {
			kept = append(kept, item)
		}
	}
	return kept, free, streak
}

func choose(waiting []candidate, now int64, size, free Resources, streak int) candidate {
	c := pick(waiting, now, size, streak)
	if c.e == nil || c.e.Cost.fits(free) {
		return c
	}
	// Drain for an aged, feasible winner. An impossible head never drains.
	if now-c.e.Eligible >= 8 {
		return candidate{}
	}
	return pick(waiting, now, free, streak)
}

// Reserve selects across all hosts of a physical pool. A nil result means no
// new charge. Reservation IDs must be unique, even after fenced absence.
func (q *Queue) Reserve(now int64, poolName, id string, a Authority) (*Reservation, error) {
	var out *Reservation
	err := q.transaction(func(s *state) error {
		if err := s.tick(now); err != nil {
			return err
		}
		if !present(id) || s.Pools[poolName] == nil {
			return ErrInvalid
		}
		if s.Reservations[id] != nil {
			return ErrConflict
		}
		waiting, free, streak := s.candidates(poolName, a)
		c := choose(waiting, now, s.Pools[poolName].Size, free, streak)
		if c.e == nil {
			return nil
		}
		e, v := c.e, c.v
		out = &Reservation{ID: id, RequestID: e.ID}
		if e.Returning {
			out.Restore = &ReturnRequested{e.Target, v.ProviderTerm, v.BarrierID, v.Revision, e.ID, id}
		}
		e.ReservationID = id
		s.Reservations[id] = &allocation{Reservation: *out}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
