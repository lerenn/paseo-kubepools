package shadowadmission

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func committedReturn(t *testing.T) (*Queue, *source, Request, Receipt) {
	t.Helper()
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	g, err := q.Reconcile(7, c.ID, s)
	check(t, err)
	_, want := sample(t)
	require(t, g != nil && g.Receipt != nil && *g.Receipt == want)
	return q, s, r, want
}

func noEvidence(t *testing.T, q *Queue, now int64, id string, r Request, a Authority, want error) {
	t.Helper()
	got, err := q.ReadyFor(now, id, r, a)
	if !errors.Is(err, want) || got != (ReadyEvidence{}) {
		t.Fatalf("ReadyFor returned %+v, %v, want zero evidence and %v", got, err, want)
	}
}

func TestReadyForRequiresCommittedReturn(t *testing.T) {
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	s.change(r, func(v *Snapshot) { v.InLimits = false })
	g, err := q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	// Storage is already bound. A new positive view cannot create a grant.
	s.change(r, func(v *Snapshot) { v.InLimits = true })
	noEvidence(t, q, 7, c.ID, r, s, ErrHeld)
	q = restart(t, q)
	noEvidence(t, q, 7, c.ID, r, s, ErrHeld)
	pending, err := q.Pending()
	check(t, err)
	require(t, slices.Equal(pending, []string{c.ID}))

	fresh := job(1, false, 1)
	submit(t, q, s, 8, fresh)
	slot, err := q.Reserve(8, fresh.Pool, "fresh", s)
	check(t, err)
	require(t, slot != nil && slot.RequestID == fresh.ID)
	commit(t, q, s, 8, slot)
	ready, err := q.Ready(8, slot.ID, s)
	check(t, err)
	require(t, slices.Equal(ready, []Request{fresh}))
	noEvidence(t, q, 8, slot.ID, fresh, s, ErrHeld)
	noEvidence(t, q, 8, slot.ID, r, s, ErrHeld)
}

func TestReadyForExactParticipant(t *testing.T) {
	q, s, r, want := committedReturn(t)
	id := want.ReservationID
	sibling := r
	sibling.Consumer, sibling.ID, sibling.Transition, sibling.Action = "interactive", "other", "prompt", "different"
	submit(t, q, s, 7, sibling)
	for _, alter := range []func(*Request){
		func(x *Request) { x.Consumer = sibling.Consumer }, func(x *Request) { x.ID = sibling.ID },
		func(x *Request) { x.Transition = sibling.Transition }, func(x *Request) { x.Action = sibling.Action },
		func(x *Request) { x.Run += "x" }, func(x *Request) { x.Revision += "x" }, func(x *Request) { x.Generation++ },
		func(x *Request) { x.SessionID += "x" }, func(x *Request) { x.CheckpointID += "x" },
		func(x *Request) { x.OwnerGeneration++ }, func(x *Request) { x.RouteGeneration++ },
		func(x *Request) { x.Cost.Units++ }, func(x *Request) { x.Worktree += "x" },
	} {
		other := r
		alter(&other)
		noEvidence(t, q, 7, id, other, s, ErrHeld)
	}
	noEvidence(t, q, 7, "missing", r, s, ErrHeld)
	// With a valid sibling, withdrawing one action must not lend it readiness.
	check(t, q.Withdraw(r.Principal, r))
	q = restart(t, q)
	noEvidence(t, q, 8, id, r, s, ErrHeld)
	got, err := q.ReadyFor(8, id, sibling, s)
	check(t, err)
	require(t, got.Receipt == want && got.Receipt.RequestID == r.ID)
	ready, err := q.Ready(8, id, s)
	check(t, err)
	require(t, slices.Equal(ready, []Request{sibling}))
	check(t, q.Finish(id, ended(id)))
	noEvidence(t, q, 8, id, sibling, s, ErrHeld)
}

func TestReadyForFreshAtEveryBoundary(t *testing.T) {
	q, s, r, want := committedReturn(t)
	id := want.ReservationID
	got, err := q.ReadyFor(8, id, r, s)
	check(t, err)
	require(t, got.AdmissionTerm == 1 && got.Receipt == want)
	got.Receipt.WriterID = "caller mutation"
	// A claim and a send can see different host facts at the same tick.
	good := s.views[r.ID]
	for _, change := range []func(*Snapshot){
		func(v *Snapshot) { v.InLimits = false }, func(v *Snapshot) { v.Approved = false },
		func(v *Snapshot) { v.Paused = true }, func(v *Snapshot) { v.Gated = true },
		func(v *Snapshot) { v.SessionVerified = false }, func(v *Snapshot) { v.Current.Action += "x" },
		func(v *Snapshot) { v.ProviderTerm-- }, func(v *Snapshot) { v.Revision-- },
		func(v *Snapshot) { v.Gateway.Authorities = 2 }, func(v *Snapshot) { v.Host.ValidUntil = 8 },
	} {
		s.change(r, change)
		noEvidence(t, q, 8, id, r, s, ErrHeld)
		s.views[r.ID] = good
	}
	noEvidence(t, q, 8, id, r, nil, ErrHeld)
	s.offline = true
	noEvidence(t, q, 8, id, r, s, ErrHeld)
	s.offline = false
	op := want.ReturnRequested
	original := s.wire[op]
	for _, wire := range [][]byte{nil, []byte(`{"status":"unknown"}`), []byte(`{"status":"absent"}`), []byte(`{"status":"bound"}`)} {
		s.wire[op] = wire
		noEvidence(t, q, 8, id, r, s, ErrHeld)
	}
	for _, change := range []func(*Receipt){
		func(x *Receipt) { x.WriterID += "x" }, func(x *Receipt) { x.ReceiptID += "x" },
		func(x *Receipt) { x.CycleID += "x" }, func(x *Receipt) { x.ReservationID += "x" },
		func(x *Receipt) { x.ProviderTerm++ }, func(x *Receipt) { x.SnapshotRevision++ },
	} {
		changed := want
		change(&changed)
		raw, err := json.Marshal(changed)
		check(t, err)
		s.wire[op] = bound(raw)
		noEvidence(t, q, 8, id, r, s, ErrHeld)
	}
	s.wire[op] = original
	again, err := q.ReadyFor(8, id, r, s)
	check(t, err)
	require(t, again.Receipt == want)
	noEvidence(t, q, 7, id, r, s, ErrFenced)
	noEvidence(t, q, r.Expires, id, r, s, ErrHeld)
}

func TestReadyForPersistsLoss(t *testing.T) {
	for name, change := range map[string]func(*Snapshot){
		"continuity and action drift": func(v *Snapshot) { v.Continuous = false; v.Current.Action += "x" },
		"new owner":                   func(v *Snapshot) { v.Current.OwnerGeneration++ },
		"new route":                   func(v *Snapshot) { v.Current.RouteGeneration++ },
		"new provider":                func(v *Snapshot) { v.ProviderTerm++ },
		"new snapshot":                func(v *Snapshot) { v.Revision++ },
		"canceled":                    func(v *Snapshot) { v.Canceled = true },
	} {
		t.Run(name, func(t *testing.T) {
			q, s, r, want := committedReturn(t)
			s.change(r, change)
			noEvidence(t, q, 8, want.ReservationID, r, s, ErrHeld)
			q = restart(t, q)
			s.register(r)
			noEvidence(t, q, 8, want.ReservationID, r, s, ErrHeld)
		})
	}
	q, s, r, want := committedReturn(t)
	check(t, q.Demand(r.CycleID))
	noEvidence(t, q, 8, want.ReservationID, r, s, ErrHeld)
}

type afterLookup struct {
	*source
	after func()
}

func (a afterLookup) Lookup(op ReturnRequested) ([]byte, error) {
	wire, err := a.source.Lookup(op)
	a.after()
	return wire, err
}

func TestReadyForFailedSave(t *testing.T) {
	q, s, r, want := committedReturn(t)
	// Move only the test directory after the locked read and valid lookup.
	// Creating the pending snapshot now fails, even for a privileged test user.
	moved := q.dir + "-offline"
	a := afterLookup{s, func() { check(t, os.Rename(q.dir, moved)) }}
	noEvidence(t, q, 8, want.ReservationID, r, a, os.ErrNotExist)
	check(t, os.Rename(moved, q.dir))
	q = restart(t, q)
	got, err := q.ReadyFor(8, want.ReservationID, r, s)
	check(t, err)
	require(t, got.Receipt == want && got.AdmissionTerm == 2)
	check(t, os.WriteFile(filepath.Join(q.dir, journal), []byte("truncated"), 0600))
	noEvidence(t, q, 8, want.ReservationID, r, s, ErrInvalid)
}

func TestReadyForTakeoverAndReplay(t *testing.T) {
	q, s, r, want := committedReturn(t)
	id := want.ReservationID
	// Start a takeover during the lookup. It must serialize with the entire read.
	next := make(chan *Queue, 1)
	failures := make(chan error, 1)
	a := afterLookup{s, func() {
		go func() {
			newer, err := Takeover(q.dir)
			failures <- err
			next <- newer
		}()
	}}
	got, err := q.ReadyFor(8, id, r, a)
	check(t, err)
	require(t, got.AdmissionTerm == 1 && got.Receipt == want)
	check(t, <-failures)
	newer := <-next
	noEvidence(t, q, 8, id, r, s, ErrFenced)
	for range 2 {
		got, err = newer.ReadyFor(8, id, r, s)
		check(t, err)
		require(t, got.AdmissionTerm == 2 && got.Receipt == want && got.Receipt.ProviderTerm == 3)
	}
	duplicate, err := newer.Reconcile(8, id, s)
	check(t, err)
	require(t, duplicate == nil)
	check(t, newer.inspect(func(st *state) error {
		require(t, len(st.Reservations) == 1 && st.Pools[r.Pool].Returns == 1)
		return nil
	}))
}

func TestReadyForNeedsCurrentDiskCoverage(t *testing.T) {
	q, s, r := fixture(t)
	r.Cost.NewDisk = 1
	s.register(r)
	proof, report := capacity("cache", 1, 1)
	report.ValidUntil = 9
	check(t, record(q, 4, proof, report))
	c := reserve(t, q, s, r)
	g, err := q.Reconcile(7, c.ID, s)
	check(t, err)
	require(t, g != nil)
	_, err = q.ReadyFor(8, c.ID, r, s)
	check(t, err)
	noEvidence(t, q, 9, c.ID, r, s, ErrHeld)
	noEvidence(t, nil, 9, c.ID, r, s, ErrFenced)
}
