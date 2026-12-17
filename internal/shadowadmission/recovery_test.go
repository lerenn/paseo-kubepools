package shadowadmission

import (
	"errors"
	"maps"
	"slices"
	"testing"
)

func TestBlockedAtEachBoundary(t *testing.T) {
	changes := map[string]func(*Snapshot){
		"paused":                func(v *Snapshot) { v.Paused = true },
		"pending gate":          func(v *Snapshot) { v.Gated = true },
		"terminal":              func(v *Snapshot) { v.Terminal = true },
		"canceled":              func(v *Snapshot) { v.Canceled = true },
		"safety stopped":        func(v *Snapshot) { v.SafetyStopped = true },
		"return cost unknown":   func(v *Snapshot) { v.StorageCostVerified = false },
		"activity unknown":      func(v *Snapshot) { v.ActivityClear = false },
		"owner transferred":     func(v *Snapshot) { v.Current.OwnerGeneration++ },
		"rerouted":              func(v *Snapshot) { v.Current.RouteGeneration++ },
		"changed revision":      func(v *Snapshot) { v.Current.Revision += "x" },
		"wrong session":         func(v *Snapshot) { v.Current.SessionID += "x" },
		"missing restoration":   func(v *Snapshot) { v.SessionVerified = false },
		"barrier lost":          func(v *Snapshot) { v.Continuous = false },
		"fence missing":         func(v *Snapshot) { v.Host.Barrier = false },
		"retention missing":     func(v *Snapshot) { v.Provider.PreservationVerified = false },
		"receipts missing":      func(v *Snapshot) { v.Gateway.Receipts = false },
		"checkpoint unverified": func(v *Snapshot) { v.CheckpointVerified = false },
		"missing retirement":    func(v *Snapshot) { v.ParkVerified = false },
		"no explicit demand":    func(v *Snapshot) { v.ReturnRequested = false },
		"authorization":         func(v *Snapshot) { v.Authorized = false },
		"expired approval":      func(v *Snapshot) { v.Approved = false },
		"limit":                 func(v *Snapshot) { v.InLimits = false },
		"dependency":            func(v *Snapshot) { v.Ready = false },
		"no host":               func(v *Snapshot) { v.Host = Capabilities{} },
		"no gateway":            func(v *Snapshot) { v.Gateway = Capabilities{} },
		"no provider":           func(v *Snapshot) { v.Provider = Capabilities{} },
		"expired":               func(v *Snapshot) { v.Host.ValidUntil = 6 },
		"ambiguous":             func(v *Snapshot) { v.Provider.Authorities = 2 },
		"unsupported":           func(v *Snapshot) { v.Gateway.Version = 2 },
	}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		t.Run(name, func(t *testing.T) {
			for stage := range 4 {
				q, s, r := fixture(t)
				if stage >= 1 {
					check(t, q.Enqueue(5, r.Principal, r, s))
				}
				if stage >= 2 {
					reserve(t, q, s, r)
				}
				if stage >= 3 {
					g, err := q.Reconcile(6, "reservation-1", s)
					check(t, err)
					require(t, g != nil)
				}
				s.change(r, changes[name])
				switch stage {
				case 0:
					require(t, errors.Is(q.Enqueue(6, r.Principal, r, s), ErrHeld))
				case 1:
					c, err := q.Reserve(6, r.Pool, "reservation-1", s)
					check(t, err)
					require(t, c == nil)
				case 2:
					g, err := q.Reconcile(6, "reservation-1", s)
					require(t, g == nil && errors.Is(err, ErrHeld))
				case 3:
					out, err := q.Ready(6, "reservation-1", s)
					require(t, len(out) == 0 && (err == nil || errors.Is(err, ErrHeld)))
				}
			}
		})
	}
}

func TestNoAutomaticReturn(t *testing.T) {
	for _, change := range []func(*Snapshot){
		func(v *Snapshot) { v.Terminal = true }, func(v *Snapshot) { v.SafetyStopped = true }, func(v *Snapshot) { v.Canceled = true },
	} {
		q, s, r := fixture(t)
		s.change(r, change)
		require(t, errors.Is(q.Enqueue(5, r.Principal, r, s), ErrHeld))
		s.register(r)
		q = restart(t, q)
		require(t, errors.Is(q.Enqueue(6, r.Principal, r, s), ErrConflict))
		c, err := q.Reserve(7, r.Pool, "another", s)
		check(t, err)
		require(t, c == nil)
	}
}

// No runtime lifecycle is simulated. A stopped turn permits a distinct
// prompt only with explicit demand and independently proven quiet activity.
func TestWorkflowAndStandalone(t *testing.T) {
	for _, mode := range []string{"gate and pause", "idle conversation", "stopped turn", "idle workflow"} {
		t.Run(mode, func(t *testing.T) {
			q, s, r := fixture(t)
			eligible := int64(9)
			if mode == "gate and pause" {
				eligible = 11
			}
			if mode == "idle workflow" {
				eligible = 12
			}
			if eligible == 9 {
				r.Consumer, r.Run, r.Transition = "interactive", "conversation", "new-prompt"
			}
			s.register(r)
			for tick := int64(5); tick <= eligible; tick++ {
				s.change(r, func(v *Snapshot) {
					v.Gated = mode == "gate and pause" && tick < 9
					v.Paused = mode == "gate and pause" && tick < 11
					v.Ready = tick >= 9 && (mode != "idle workflow" || tick >= 12)
					v.ReturnRequested = tick >= 9
					v.ActivityClear = tick >= 8
				})
				if tick == 10 {
					q = restart(t, q)
				}
				err := q.Enqueue(tick, r.Principal, r, s)
				if tick < eligible {
					require(t, errors.Is(err, ErrHeld))
				} else {
					check(t, err)
				}
			}
			check(t, q.Enqueue(eligible, r.Principal, r, s))
			c, err := q.Reserve(eligible+1, r.Pool, "reservation-1", s)
			check(t, err)
			require(t, c != nil)
			raw := s.wire[*c.Restore]
			delete(s.wire, *c.Restore)
			g, err := q.Reconcile(eligible+2, c.ID, s)
			require(t, g == nil && errors.Is(err, ErrHeld))
			s.wire[*c.Restore] = raw
			g, err = q.Reconcile(eligible+3, c.ID, s)
			check(t, err)
			require(t, g != nil && g.Receipt.SessionID == r.SessionID)
			out, err := q.Ready(eligible+4, c.ID, s)
			check(t, err)
			require(t, slices.Equal(out, []Request{r}))
		})
	}
}

func TestCurrentStorageFence(t *testing.T) {
	for _, drift := range []func(*Snapshot){
		func(v *Snapshot) { v.ProviderTerm++ }, func(v *Snapshot) { v.Revision++ }, func(v *Snapshot) { v.BarrierID += "x" },
	} {
		q, s, r := fixture(t)
		c := reserve(t, q, s, r)
		q = restart(t, q)
		s.change(r, drift)
		// Even a stale bound response must fail against the current view.
		for _, wire := range [][]byte{s.wire[*c.Restore], []byte(`{"status":"unknown"}`)} {
			s.wire[*c.Restore] = wire
			g, err := q.Reconcile(8, c.ID, s)
			require(t, g == nil && errors.Is(err, ErrHeld))
			pending, err := q.Pending()
			check(t, err)
			require(t, slices.Equal(pending, []string{c.ID}))
			again, err := q.Reserve(8, r.Pool, "other", s)
			check(t, err)
			require(t, again == nil)
		}
	}
}

func TestInvalidationAndSecondCycle(t *testing.T) {
	q, s, r := fixture(t)
	check(t, q.Demand(r.CycleID))
	q = restart(t, q)
	require(t, errors.Is(q.Enqueue(5, r.Principal, r, s), ErrConflict))
	q, s, r = fixture(t)
	c := reserve(t, q, s, r)
	check(t, q.Demand(r.CycleID))
	g, err := q.Reconcile(6, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	check(t, q.Demand(r.CycleID))
	q = restart(t, q)
	g, err = q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))

	q, s, r = fixture(t)
	c = reserve(t, q, s, r)
	g, err = q.Reconcile(6, c.ID, s)
	check(t, err)
	require(t, g != nil)
	next := r
	next.CycleID, next.ID, next.Transition = "cycle-2", "return-2", "later"
	next.RouteGeneration++
	submit(t, q, s, 7, next)
	again, err := q.Reserve(7, r.Pool, "later", s)
	check(t, err)
	require(t, again == nil)
	require(t, errors.Is(q.Finish(c.ID, nil), ErrHeld))
	check(t, q.Finish(c.ID, ended(c.ID)))
	newer, err := q.Reserve(8, r.Pool, "later", s)
	check(t, err)
	require(t, newer != nil && newer.RequestID == next.ID)
	s.wire[*newer.Restore] = s.wire[*c.Restore]
	g, err = q.Reconcile(8, newer.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	commit(t, q, s, 9, newer)
	out, err := q.Ready(9, c.ID, s)
	require(t, len(out) == 0 && errors.Is(err, ErrHeld))
}

func TestBoundWhilePaused(t *testing.T) {
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	s.change(r, func(v *Snapshot) { v.Paused = true })
	g, err := q.Reconcile(6, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	q = restart(t, q)
	s.register(r)
	original := s.wire[*c.Restore]
	s.wire[*c.Restore] = []byte(`{"status":"absent"}`)
	g, err = q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	s.confirm(*c.Restore)
	g, err = q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	s.wire[*c.Restore] = original
	g, err = q.Reconcile(7, c.ID, s)
	check(t, err)
	require(t, g != nil)
}

func TestWithdrawalWinsAndLostGrantAck(t *testing.T) {
	q, s, r := fixture(t)
	check(t, q.Withdraw(r.Principal, r))
	q = restart(t, q)
	require(t, errors.Is(q.Enqueue(5, r.Principal, r, s), ErrConflict))

	q, s, r = fixture(t)
	c := reserve(t, q, s, r)
	_, err := q.Reconcile(6, c.ID, s)
	check(t, err)
	q = restart(t, q)
	st, err := q.Status(r.Principal, r)
	check(t, err)
	require(t, st.Committed && st.ReservationID == c.ID && st.Eligible == 5)
	g, err := q.Reconcile(7, st.ReservationID, s)
	check(t, err)
	require(t, g == nil)
	check(t, q.Withdraw(r.Principal, r))
	st, err = q.Status(r.Principal, r)
	check(t, err)
	require(t, st.Committed && st.Withdrawn)
	out, err := q.Ready(7, c.ID, s)
	check(t, err)
	require(t, len(out) == 0)
}

func TestOldProviderViewCannotRecoverGrant(t *testing.T) {
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	s.change(r, func(v *Snapshot) { v.ProviderTerm++ })
	g, err := q.Reconcile(6, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	q = restart(t, q)
	s.register(r)
	g, err = q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
}

func TestResealCannotUndoConfirmedGap(t *testing.T) {
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	s.change(r, func(v *Snapshot) { v.Continuous = false })
	_, err := q.Reconcile(6, c.ID, s)
	require(t, errors.Is(err, ErrHeld))
	s.register(r)
	q = restart(t, q)
	g, err := q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
}

func TestUnavailableThenOriginalProvider(t *testing.T) {
	q, s, r := fixture(t)
	check(t, q.Enqueue(5, r.Principal, r, s))
	q = restart(t, q)
	for _, mutate := range []func(*Snapshot){
		func(v *Snapshot) { v.Provider = Capabilities{} },
		func(v *Snapshot) { v.Gateway.Version = 0 },
		func(v *Snapshot) { v.Current.RouteID = "substitute" },
	} {
		s.register(r)
		s.change(r, mutate)
		c, err := q.Reserve(6, r.Pool, "blocked", s)
		check(t, err)
		require(t, c == nil)
	}
	s.register(r)
	st, err := q.Status(r.Principal, r)
	check(t, err)
	require(t, st.Eligible == 5 && st.Sequence == 1 && st.ReservationID == "")
	c, err := q.Reserve(7, r.Pool, "reservation-1", s)
	check(t, err)
	require(t, c != nil && c.Restore.RouteID == r.RouteID)
}

func TestWinningSiblingWithdrawsBeforeConfirmation(t *testing.T) {
	q, s, first := fixture(t)
	other := first
	other.Consumer, other.ID, other.Transition = "interactive", "second", "prompt"
	submit(t, q, s, 4, first)
	submit(t, q, s, 5, other)
	c := reserve(t, q, s, first)
	check(t, q.Withdraw(first.Principal, first))
	q = restart(t, q)
	g, err := q.Reconcile(7, c.ID, s)
	check(t, err)
	require(t, g != nil && g.Receipt.RequestID == first.ID && g.Receipt.ReturnRequested == *c.Restore)
	ready, err := q.Ready(8, c.ID, s)
	check(t, err)
	require(t, slices.Equal(ready, []Request{other}))
	g, err = q.Reconcile(8, c.ID, s)
	check(t, err)
	require(t, g == nil)
	next, err := q.Reserve(8, first.Pool, "duplicate", s)
	check(t, err)
	require(t, next == nil)
}

func TestExpiryClosesOnlyUncommittedFresh(t *testing.T) {
	for _, returning := range []bool{false, true} {
		_, s, _ := fixture(t)
		q := newQueue(t, Resources{Units: 1})
		original := job(1, returning, 1)
		original.Expires = 7
		submit(t, q, s, 4, original)
		c, err := q.Reserve(5, original.Pool, "old", s)
		check(t, err)
		require(t, c != nil)
		q = restart(t, q)
		g, err := q.Reconcile(7, c.ID, nil)
		require(t, g == nil && errors.Is(err, ErrHeld))
		st, err := q.Status(original.Principal, original)
		check(t, err)
		require(t, st.Closed == !returning)
		other := job(2, false, 1)
		submit(t, q, s, 7, other)
		next, err := q.Reserve(7, other.Pool, "next", s)
		check(t, err)
		require(t, (next == nil) == returning)
	}
}

func TestActionDriftAndGapAreStillPermanent(t *testing.T) {
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	s.change(r, func(v *Snapshot) { v.Continuous = false; v.Current.Revision = "changed" })
	g, err := q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	s.register(r)
	q = restart(t, q)
	st, err := q.Status(r.Principal, r)
	check(t, err)
	require(t, st.Invalidated)
	g, err = q.Reconcile(8, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
}
