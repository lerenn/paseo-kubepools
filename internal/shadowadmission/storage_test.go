package shadowadmission

import (
	"encoding/json"
	"errors"
	"testing"
)

func capacity(id string, rev, size int64) (capacityReturn, DiskReport) {
	scope := DiskScope{
		WorkspaceID: "workspace-" + id, CycleID: "cycle-" + id, OwnerID: "owner", OwnerGeneration: 1,
		RouteID: "route", RouteGeneration: 2, ProviderTerm: 3, BarrierID: "barrier", SnapshotRevision: 4,
		CheckpointID: "saved", OperationID: "release-" + id, PlanID: "plan", AuthorityID: "accounting",
		PoolID: "shared", Topology: "zone", StorageClass: "durable", ClaimUID: "claim-" + id, VolumeUID: "volume-" + id,
	}
	return capacityReturn{scope, "sandbox.capacity-return.v1", true, size, 0},
		DiskReport{Scope: scope, Revision: rev, Confirmed: true, ValidUntil: 20, Allocatable: size, Quota: size, Backing: size}
}

func record(q *Queue, now int64, c capacityReturn, d DiskReport) error {
	wire, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return q.RecordDisk(now, d.Scope, wire, d)
}

func TestPruningInsideRetainedClaimAddsNoCapacity(t *testing.T) {
	q, s, _ := fixture(t)
	r := job(1, false, 1)
	r.Cost.NewDisk = 1
	submit(t, q, s, 1, r)
	capacityProof, d := capacity("cache", 1, 1)
	d.PrunedBytes = 4 << 30
	for _, change := range []func(*capacityReturn){
		func(x *capacityReturn) { x.ProvisionedReturnedBytes = 0 },
		func(x *capacityReturn) { x.FinalizersSettled = false },
		func(x *capacityReturn) { x.ClaimUID = "wrong" },
		func(x *capacityReturn) { x.OwnerGeneration++ },
		func(x *capacityReturn) { x.ProviderTerm++ },
		func(x *capacityReturn) { x.CycleID = "other" },
		func(x *capacityReturn) { x.PoolID = "other" },
		func(x *capacityReturn) { x.UsableCreditBytes = 1 },
	} {
		bad := capacityProof
		change(&bad)
		require(t, record(q, 1, bad, d) != nil)
		c, err := q.Reserve(1, r.Pool, "first", s)
		check(t, err)
		require(t, c == nil)
	}
	for i, change := range []func(*DiskReport){
		func(x *DiskReport) { x.Confirmed = false },
		func(x *DiskReport) { x.Backing = 0 },
		func(x *DiskReport) { x.Quota = 0 },
		func(x *DiskReport) { x.Allocatable = 0 },
	} {
		limited := d
		limited.Revision = int64(i + 1)
		change(&limited)
		check(t, record(q, 2, capacityProof, limited))
		c, err := q.Reserve(2, r.Pool, "first", s)
		check(t, err)
		require(t, c == nil)
	}
	d.Revision = 5
	check(t, record(q, 4, capacityProof, d))
	c, err := q.Reserve(4, r.Pool, "other", s)
	check(t, err)
	require(t, c != nil && c.RequestID == r.ID)
	commit(t, q, s, 4, c)
	check(t, q.Finish(c.ID, ended(c.ID)))
	q = restart(t, q)
	next := job(2, false, 1)
	next.Cost.NewDisk = 1
	submit(t, q, s, 5, next)
	check(t, record(q, 5, capacityProof, d))
	d.Revision++
	check(t, record(q, 5, capacityProof, d))
	c, err = q.Reserve(5, r.Pool, "next", s)
	check(t, err)
	require(t, c == nil)
}

func TestReturnStorageWait(t *testing.T) {
	q, s, r := fixture(t)
	r.Cost.Units = 4
	r.Cost.NewDisk = 1
	submit(t, q, s, 0, r)
	// Aged, full-pool return with missing disk must not drain fitting work.
	for tick := int64(1); tick <= 10; tick++ {
		peer := job(int(tick), false, 1)
		submit(t, q, s, tick, peer)
		c, err := q.Reserve(tick, r.Pool, peer.ID, s)
		check(t, err)
		require(t, c != nil && c.RequestID == peer.ID && c.Restore == nil)
		commit(t, q, s, tick, c)
		check(t, q.Finish(c.ID, ended(c.ID)))
	}
	q = restart(t, q)
	st, err := q.Status(r.Principal, r)
	check(t, err)
	require(t, st.Eligible == 0 && st.Sequence == 1 && st.ReservationID == "")
	proof, d := capacity("cache", 2, 1)
	d.ValidUntil = 12
	check(t, record(q, 11, proof, d))
	c, err := q.Reserve(11, r.Pool, "reservation-1", s)
	check(t, err)
	require(t, c != nil && c.RequestID == r.ID)
	g, err := q.Reconcile(12, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	d.ValidUntil = 20
	require(t, errors.Is(record(q, 12, proof, d), ErrFenced))
	d.Revision++
	check(t, record(q, 13, proof, d))
	g, err = q.Reconcile(13, c.ID, s)
	check(t, err)
	require(t, g != nil && g.Receipt.ReturnRequested == *c.Restore)
	g, err = q.Reconcile(14, c.ID, s)
	check(t, err)
	require(t, g == nil)
}

func TestCreditSurvivesOnlyOnce(t *testing.T) {
	const size = 8 << 30
	q := newQueue(t, Resources{Units: 4, NewDisk: size, Attachments: 1})
	_, s, r := fixture(t)
	r.Cost.NewDisk = size
	fresh := job(1, false, 1)
	fresh.Cost.NewDisk = size
	submit(t, q, s, 5, fresh)
	s.register(r)
	s.change(r, func(v *Snapshot) { v.Paused = true })
	for tick := int64(5); tick <= 7; tick++ {
		c, err := q.Reserve(tick, r.Pool, "first", s)
		check(t, err)
		require(t, c == nil)
	}
	first, d := capacity("first", 1, size)
	check(t, record(q, 8, first, d))
	c, err := q.Reserve(9, r.Pool, "fresh", s)
	check(t, err)
	require(t, c != nil && c.RequestID == fresh.ID)
	commit(t, q, s, 9, c)
	for _, tick := range []int64{9, 10} {
		require(t, errors.Is(q.Enqueue(tick, r.Principal, r, s), ErrHeld))
	}
	check(t, record(q, 10, first, d))
	s.register(r)
	check(t, q.Enqueue(11, r.Principal, r, s))
	check(t, q.Enqueue(11, r.Principal, r, s))
	for _, tick := range []int64{11, 12} {
		if tick == 12 {
			q = restart(t, q)
			check(t, q.Finish(c.ID, ended(c.ID)))
			d.Revision++
			check(t, record(q, 12, first, d))
		}
		next, err := q.Reserve(tick, r.Pool, "reservation-1", s)
		check(t, err)
		require(t, next == nil)
	}
	st, err := q.Status(r.Principal, r)
	check(t, err)
	require(t, st.Eligible == 11 && st.ReservationID == "")
	second, d := capacity("second", 3, size)
	check(t, record(q, 13, second, d))
	c, err = q.Reserve(14, r.Pool, "reservation-1", s)
	check(t, err)
	require(t, c != nil && c.RequestID == r.ID)
	st, err = q.Status(r.Principal, r)
	check(t, err)
	require(t, !st.Committed)
	wire := s.wire[*c.Restore]
	delete(s.wire, *c.Restore)
	g, err := q.Reconcile(15, c.ID, s)
	require(t, g == nil && errors.Is(err, ErrHeld))
	s.wire[*c.Restore] = wire
	g, err = q.Reconcile(16, c.ID, s)
	check(t, err)
	require(t, g != nil && g.Receipt.ReturnRequested == *c.Restore)
	q = restart(t, q)
	check(t, record(q, 16, second, d))
	g, err = q.Reconcile(16, c.ID, s)
	check(t, err)
	require(t, g == nil)
	other := job(3, false, 1)
	other.Cost.NewDisk = 1
	submit(t, q, s, 17, other)
	c, err = q.Reserve(17, r.Pool, "no-double-credit", s)
	check(t, err)
	require(t, c == nil)
}

func TestFinishedDiskStillConsumesLatestInventory(t *testing.T) {
	_, s, _ := fixture(t)
	q := newQueue(t, Resources{Units: 2, NewDisk: 10})
	a, d := capacity("a", 1, 5)
	check(t, record(q, 1, a, d))
	b, d := capacity("b", 2, 5)
	d.Allocatable, d.Backing, d.Quota = 10, 10, 10
	check(t, record(q, 2, b, d))
	d.Revision++
	d.Backing = 5
	check(t, record(q, 3, b, d))
	for i := range 2 {
		r := job(i, false, 1)
		r.Cost.NewDisk = 5
		submit(t, q, s, 3, r)
	}
	first, err := q.Reserve(4, "shared", "one", s)
	check(t, err)
	require(t, first != nil)
	commit(t, q, s, 4, first)
	check(t, q.Finish(first.ID, ended(first.ID)))
	q = restart(t, q)
	check(t, record(q, 5, b, d))
	second, err := q.Reserve(5, "shared", "two", s)
	check(t, err)
	require(t, second == nil)
	// A new authoritative report can confirm fresh backing for the
	// remaining unspent credit. The previous report cannot do so.
	d.Revision++
	check(t, record(q, 6, b, d))
	second, err = q.Reserve(6, "shared", "two", s)
	check(t, err)
	require(t, second != nil && second.RequestID != first.RequestID)
}
