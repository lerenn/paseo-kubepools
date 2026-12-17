package shadowadmission

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func require(t *testing.T, b bool) {
	t.Helper()
	if !b {
		t.Fatal("unexpected shadow admission result")
	}
}

func newQueue(t *testing.T, size Resources) *Queue {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "queue")
	check(t, Create(dir, map[string]Resources{"shared": size}))
	q, err := Takeover(dir)
	check(t, err)
	return q
}

func restart(t *testing.T, old *Queue) *Queue {
	t.Helper()
	q, err := Takeover(old.dir)
	check(t, err)
	_, err = old.Pending()
	require(t, errors.Is(err, ErrFenced))
	return q
}

// Synthetic host and provider. The wire records are observations, never a
// writer implementation. Every observation must be keyed by the exact intent.
type source struct {
	views   map[string]Snapshot
	wire    map[ReturnRequested][]byte
	offline bool
}

func (s *source) Observe(r Request) (Snapshot, error) {
	if s.offline {
		return Snapshot{}, ErrHeld
	}
	v, ok := s.views[r.ID]
	if !ok {
		return Snapshot{}, ErrHeld
	}
	return v, nil
}

func (s *source) Lookup(op ReturnRequested) ([]byte, error) {
	if s.offline {
		return nil, ErrHeld
	}
	return s.wire[op], nil
}

func (s *source) register(r Request) {
	c := Capabilities{1, 1, 1000, true, true, true, true, true}
	s.views[r.ID] = Snapshot{Current: r, Host: c, Gateway: c, Provider: c,
		ProviderTerm: 3, Revision: 12, BarrierID: "barrier-1",
		StorageCostVerified: true, ActivityClear: true, Continuous: true, Authorized: true, Approved: true, InLimits: true, Ready: true,
		ReturnRequested: r.Returning, ParkVerified: r.Returning, CheckpointVerified: true, SessionVerified: true}
}

func (s *source) change(r Request, mutate func(*Snapshot)) {
	v := s.views[r.ID]
	mutate(&v)
	s.views[r.ID] = v
}

func fixture(t *testing.T) (*Queue, *source, Request) {
	raw, receipt := sample(t)
	r := Request{
		Principal: Principal{"east", "project", "workflow"},
		Placement: Placement{Target: receipt.Target, Pool: "shared", Profile: "large", Isolation: "private", Worktree: "tree-a", Cost: Resources{1, 1, 0}},
		ID:        "return-1", Run: "task", Transition: "next", Action: "digest", Revision: "revision", Generation: 3, Expires: 20, Returning: true,
	}
	s := &source{views: map[string]Snapshot{}, wire: map[ReturnRequested][]byte{receipt.ReturnRequested: bound(raw)}}
	s.register(r)
	return newQueue(t, Resources{4, 1, 1}), s, r
}

func reserve(t *testing.T, q *Queue, s *source, r Request) *Reservation {
	t.Helper()
	check(t, q.Enqueue(5, r.Principal, r, s))
	c, err := q.Reserve(6, r.Pool, "reservation-1", s)
	check(t, err)
	require(t, c != nil && c.RequestID == r.ID && c.Restore != nil)
	return c
}

func TestLostReplyAndEventGap(t *testing.T) {
	q, s, r := fixture(t)
	raw, want := sample(t)
	c := reserve(t, q, s, r)
	require(t, *c.Restore == want.ReturnRequested)
	// Discard the handoff reply and all notifications. Reopen the queue
	// and independently read an already persisted provider fixture.
	q = restart(t, q)
	pending, err := q.Pending()
	check(t, err)
	require(t, slices.Equal(pending, []string{c.ID}))
	s.offline = true
	g, err := q.Reconcile(7, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	s.offline = false
	s.wire[*c.Restore] = []byte(`{"status":"unknown"}`)
	g, err = q.Reconcile(8, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	again, err := q.Reserve(8, r.Pool, "retry", s)
	check(t, err)
	require(t, again == nil)
	s.wire[*c.Restore] = bound(raw)
	g, err = q.Reconcile(9, c.ID, s)
	check(t, err)
	require(t, g != nil && *g.Receipt == want)
	g.Receipt.WriterID = "caller mutation"
	q = restart(t, q)
	for range 3 {
		g, err = q.Reconcile(10, c.ID, s)
		check(t, err)
		require(t, g == nil)
	}
	out, err := q.Ready(10, c.ID, s)
	check(t, err)
	require(t, slices.Equal(out, []Request{r}))
	for _, change := range []func(*Receipt){
		func(x *Receipt) { x.WriterID = "different" }, func(x *Receipt) { x.ReceiptID = "other" },
	} {
		x := want
		change(&x)
		wire, _ := json.Marshal(x)
		s.wire[*c.Restore] = bound(wire)
		out, err = q.Ready(10, c.ID, s)
		require(t, len(out) == 0 && errors.Is(err, ErrHeld))
	}
	s.wire[*c.Restore] = []byte(`{"status":"absent"}`)
	_, err = q.Reconcile(10, c.ID, s)
	require(t, errors.Is(err, ErrHeld))
}

func TestConcurrentRetries(t *testing.T) {
	q, s, r := fixture(t)
	const workers = 8
	var wg sync.WaitGroup
	var reservations, grants int
	var mu sync.Mutex
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := q.Enqueue(5, r.Principal, r, s); err != nil {
				t.Error(err)
				return
			}
			c, err := q.Reserve(5, r.Pool, fmt.Sprint("attempt-", i), s)
			if err != nil {
				t.Error(err)
				return
			}
			if c != nil {
				mu.Lock()
				reservations++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	require(t, reservations == 1)
	q = restart(t, q)
	check(t, q.Enqueue(6, r.Principal, r, s))
	var op ReturnRequested
	check(t, q.inspect(func(st *state) error {
		e := st.Entries[r.ID]
		require(t, len(st.Entries) == 1 && len(st.Reservations) == 1 && e.Sequence == 1 && e.Eligible == 5)
		op = *st.Reservations[e.ReservationID].Restore
		return nil
	}))
	s.confirm(op)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, err := q.Reconcile(7, op.ReservationID, s)
			if err != nil {
				t.Error(err)
			}
			if g != nil {
				mu.Lock()
				grants++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	require(t, grants == 1)
}

func (s *source) confirm(op ReturnRequested) {
	data, err := json.Marshal(Receipt{op, "sandbox.restore.v1", "receipt-" + op.ReservationID, "writer-" + op.ReservationID})
	if err != nil {
		panic(err)
	}
	s.wire[op] = bound(data)
}

func TestConflictingRetries(t *testing.T) {
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	for _, mutate := range []func(*Request){
		func(x *Request) { x.Action += "x" }, func(x *Request) { x.RouteID += "x" },
		func(x *Request) { x.SessionID += "x" }, func(x *Request) { x.Revision += "x" },
		func(x *Request) { x.Cost.Units++ }, func(x *Request) { x.Worktree += "x" },
		func(x *Request) { x.ID += "x" }, func(x *Request) { x.Generation-- },
	} {
		x := r
		mutate(&x)
		require(t, errors.Is(q.Enqueue(6, x.Principal, x, s), ErrConflict))
		require(t, errors.Is(q.Withdraw(x.Principal, x), ErrConflict))
	}
	_, err := q.Reserve(6, r.Pool, c.ID, s)
	require(t, errors.Is(err, ErrConflict))
	g, err := q.Reconcile(6, c.ID, s)
	check(t, err)
	require(t, g != nil)
}

func TestSiblingsAndOrderedPrompts(t *testing.T) {
	q, s, workflow := fixture(t)
	check(t, q.Enqueue(5, workflow.Principal, workflow, s))
	s.change(workflow, func(v *Snapshot) { v.Paused = true })
	first := workflow
	first.Consumer, first.Run, first.ID, first.Transition = "interactive", "conversation", "one", "prompt-1"
	second := first
	second.ID, second.Transition, second.Action = "two", "prompt-2", "other"
	for _, r := range []Request{first, second, first} {
		s.register(r)
		check(t, q.Enqueue(6, r.Principal, r, s))
	}
	for i := range 2 {
		bad := second
		bad.ID, bad.Transition = "third", "prompt-3"
		if i == 0 {
			bad.Privileged = true
		} else {
			bad.WorkspaceID = "elsewhere"
		}
		s.register(bad)
		require(t, errors.Is(q.Enqueue(6, bad.Principal, bad, s), ErrConflict))
	}
	c, err := q.Reserve(6, first.Pool, "shared", s)
	check(t, err)
	require(t, c != nil && c.RequestID == first.ID)
	check(t, q.Withdraw(workflow.Principal, workflow))
	require(t, errors.Is(q.Withdraw(workflow.Principal, first), ErrConflict))
	s.confirm(*c.Restore)
	g, err := q.Reconcile(7, c.ID, s)
	check(t, err)
	require(t, g != nil)
	out, err := q.Ready(7, c.ID, s)
	check(t, err)
	require(t, slices.Equal(out, []Request{first, second}))
	check(t, q.Withdraw(first.Principal, first))
	out, err = q.Ready(8, c.ID, s)
	check(t, err)
	require(t, slices.Equal(out, []Request{second}))
	more, err := q.Reserve(8, first.Pool, "another", s)
	check(t, err)
	require(t, more == nil)
}

func TestWithdrawalAndAbsence(t *testing.T) {
	q, s, r := fixture(t)
	c := reserve(t, q, s, r)
	check(t, q.Withdraw(r.Principal, r))
	check(t, q.Withdraw(r.Principal, r))
	q = restart(t, q)
	require(t, errors.Is(q.Enqueue(7, r.Principal, r, s), ErrConflict))
	for _, wire := range []string{"", `{"status":"unknown"}`, `{"status":"absent","receipt":null}`} {
		s.wire[*c.Restore] = []byte(wire)
		g, err := q.Reconcile(7, c.ID, s)
		require(t, g == nil && errors.Is(err, ErrHeld))
		pending, err := q.Pending()
		check(t, err)
		require(t, len(pending) == 1)
	}
	s.wire[*c.Restore] = []byte(`{"status":"absent"}`)
	g, err := q.Reconcile(7, c.ID, s)
	check(t, err)
	require(t, g == nil)
	s.confirm(*c.Restore)
	g, err = q.Reconcile(8, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrConflict))
	pending, err := q.Pending()
	check(t, err)
	require(t, len(pending) == 0)
}

func TestJournalIntegrity(t *testing.T) {
	q, s, r := fixture(t)
	reserve(t, q, s, r)
	path := filepath.Join(q.dir, journal)
	check(t, os.WriteFile(filepath.Join(q.dir, ".pending-orphan"), []byte("partial"), 0600))
	q = restart(t, q)
	require(t, Create(q.dir, map[string]Resources{"shared": {Units: 1}}) != nil)
	data, err := os.ReadFile(path)
	check(t, err)
	data[len(data)-2] ^= 1
	check(t, os.WriteFile(path, data, 0600))
	_, err = Takeover(q.dir)
	require(t, errors.Is(err, ErrInvalid))
	check(t, os.Remove(path))
	_, err = Takeover(q.dir)
	require(t, errors.Is(err, os.ErrNotExist))
}
