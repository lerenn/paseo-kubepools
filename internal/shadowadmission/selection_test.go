package shadowadmission

import (
	"fmt"
	"slices"
	"testing"
)

type ended string

func (e ended) Ended(c Reservation, g Grant) bool {
	return string(e) == c.ID && g.ReservationID == c.ID &&
		(c.Restore == nil && g.Receipt == nil || c.Restore != nil && g.Receipt != nil && *c.Restore == g.Receipt.ReturnRequested)
}

func job(i int, returning bool, units int) Request {
	id := fmt.Sprint(i)
	r := Request{
		Principal: Principal{"east", "project", "user"},
		Placement: Placement{Target: Target{WorkspaceID: id, OwnerID: "owner", OwnerGeneration: 1, RouteID: "route", RouteGeneration: 1},
			Pool: "shared", Profile: "standard", Isolation: "private", Worktree: "tree", Cost: Resources{Units: units}},
		ID: id, Run: id, Transition: "next", Action: "digest", Revision: "revision", Generation: 1, Expires: 1000, Returning: returning,
	}
	if returning {
		r.CycleID, r.CheckpointID, r.SessionID = "cycle-"+id, "saved-"+id, "session-"+id
	}
	return r
}

func submit(t *testing.T, q *Queue, s *source, now int64, r Request) {
	t.Helper()
	s.register(r)
	check(t, q.Enqueue(now, r.Principal, r, s))
}

func commit(t *testing.T, q *Queue, s *source, now int64, c *Reservation) {
	t.Helper()
	if c.Restore != nil {
		s.confirm(*c.Restore)
	}
	g, err := q.Reconcile(now, c.ID, s)
	check(t, err)
	require(t, g != nil && g.ReservationID == c.ID && (c.Restore == nil) == (g.Receipt == nil))
}

func TestPreferenceAcrossRestart(t *testing.T) {
	_, s, _ := fixture(t)
	q := newQueue(t, Resources{Units: 1})
	for i := 1; i <= 4; i++ {
		submit(t, q, s, 0, job(i, i > 1, 1))
	}
	for tick, id := range []string{"2", "3", "1", "4"} {
		now := int64(tick)
		if tick == 2 {
			q = restart(t, q)
		}
		c, err := q.Reserve(now, "shared", "res-"+id, s)
		check(t, err)
		require(t, c != nil && c.RequestID == id)
		commit(t, q, s, now, c)
		duplicate, err := q.Reconcile(now, c.ID, s)
		check(t, err)
		require(t, duplicate == nil)
		check(t, q.Finish(c.ID, ended(c.ID)))
	}
}

func TestLargeDrain(t *testing.T) {
	_, s, _ := fixture(t)
	q := newQueue(t, Resources{Units: 4})
	for i, units := range []int{1, 2} {
		r := job(i, false, units)
		submit(t, q, s, 0, r)
		c, err := q.Reserve(0, "shared", r.ID, s)
		check(t, err)
		commit(t, q, s, 0, c)
	}
	for i, units := range []int{5, 4, 1, 1} {
		submit(t, q, s, 0, job(i+2, false, units))
	}
	c, err := q.Reserve(7, "shared", "backfill", s)
	check(t, err)
	require(t, c != nil && c.RequestID == "4")
	commit(t, q, s, 7, c)
	check(t, q.Finish("1", ended("1")))
	check(t, q.Finish(c.ID, ended(c.ID)))
	c, err = q.Reserve(8, "shared", "drain", s)
	check(t, err)
	require(t, c == nil)
	check(t, q.Finish("0", ended("0")))
	c, err = q.Reserve(9, "shared", "large", s)
	check(t, err)
	require(t, c != nil && c.RequestID == "3")
}

func TestMultiResourceFit(t *testing.T) {
	q, s, back := fixture(t)
	capa, d := capacity("initial", 1, 1)
	check(t, record(q, 0, capa, d))
	fresh := job(1, false, 1)
	fresh.Host = "west"
	fresh.Cost = Resources{Units: 1, Attachments: 1, NewDisk: 1}
	impossible := job(2, false, 1)
	impossible.Cost.NewDisk = 2
	submit(t, q, s, 1, impossible)
	submit(t, q, s, 1, fresh)
	submit(t, q, s, 1, back)
	s.change(fresh, func(v *Snapshot) { v.Paused = true })
	c, err := q.Reserve(2, "shared", "reattach", s)
	check(t, err)
	require(t, c != nil && c.RequestID == back.ID)
	s.change(fresh, func(v *Snapshot) { v.Paused = false })
	other, err := q.Reserve(3, "shared", "no-attach", s)
	check(t, err)
	require(t, other == nil)
	diskOnly := job(3, false, 1)
	diskOnly.Cost.NewDisk = 1
	submit(t, q, s, 3, diskOnly)
	other, err = q.Reserve(3, "shared", "disk", s)
	check(t, err)
	require(t, other != nil && other.RequestID == diskOnly.ID)
}

func TestRetryAgeAndPriority(t *testing.T) {
	q, s, r := fixture(t)
	fresh := job(2, false, 1)
	peer := r
	peer.ID, peer.Transition = "peer", "other"
	submit(t, q, s, 0, r)
	submit(t, q, s, 1, peer)
	submit(t, q, s, 2, fresh)
	s.change(peer, func(v *Snapshot) { v.Priority = 2 })
	s.offline = true
	c, err := q.Reserve(3, "shared", "unavailable", s)
	check(t, err)
	require(t, c == nil)
	s.offline = false
	check(t, q.Withdraw(peer.Principal, peer))
	check(t, q.Enqueue(4, r.Principal, r, s))
	s.change(fresh, func(v *Snapshot) { v.Priority = 2 })
	c, err = q.Reserve(4, "shared", "urgent", s)
	check(t, err)
	require(t, c != nil && c.RequestID == fresh.ID)
	q = restart(t, q)
	check(t, q.inspect(func(st *state) error {
		require(t, st.Entries[r.ID].Eligible == 0 && st.Entries[r.ID].Sequence == 1)
		return nil
	}))
}

func TestMixedDemand(t *testing.T) {
	_, s, _ := fixture(t)
	q := newQueue(t, Resources{Units: 4})
	submit(t, q, s, 0, job(1, false, 5))
	releases := map[int][]string{}
	seen := map[string]bool{}
	waits := map[bool][]int{}
	active := map[bool]int{}
	free := 4
	for tick := 0; tick < 200; tick++ {
		if tick == 60 {
			q = restart(t, q)
		}
		for _, id := range releases[tick] {
			check(t, q.Finish("res-"+id, ended("res-"+id)))
			free += s.views[id].Current.Cost.Units
		}
		if tick < 120 {
			for class := range 2 {
				i := 2 + tick*2 + class
				units := 1
				if i%13 == 0 {
					units = 4
				}
				r := job(i, class == 1, units)
				r.Host = []string{"west", "east"}[(tick/3+class)%2]
				submit(t, q, s, int64(tick), r)
				s.change(r, func(v *Snapshot) { v.Priority = (tick + class) % 3 })
			}
		}
		for free > 0 && len(seen) < 240 {
			now := int64(tick)
			// Compare the winning sequence against reversed input with the
			// same provider clock before doing the real journal transaction.
			var expected string
			check(t, q.inspect(func(st *state) error {
				st.Now = now
				list, available, streak := st.candidates("shared", s)
				first := choose(list, now, st.Pools["shared"].Size, available, streak)
				slices.Reverse(list)
				reversed := choose(list, now, st.Pools["shared"].Size, available, streak)
				require(t, first == reversed)
				if first.e != nil {
					expected = first.e.ID
				}
				return nil
			}))
			c, err := q.Reserve(now, "shared", "res-"+expected, s)
			check(t, err)
			if c == nil {
				require(t, expected == "")
				break
			}
			require(t, c.RequestID == expected && !seen[expected] && expected != "1")
			seen[expected] = true
			r := s.views[expected].Current
			free -= r.Cost.Units
			require(t, free >= 0)
			commit(t, q, s, now, c)
			releases[tick+2] = append(releases[tick+2], expected)
			var i int
			_, err = fmt.Sscan(expected, &i)
			check(t, err)
			waits[r.Returning] = append(waits[r.Returning], tick-(i-2)/2)
			if tick < 120 {
				active[r.Returning]++
			}
		}
		if tick == 119 {
			for i := 2; i < 82; i++ {
				require(t, seen[fmt.Sprint(i)])
			}
		}
	}
	require(t, free == 4 && len(seen) == 240)
	for _, returning := range []bool{false, true} {
		w := waits[returning]
		slices.Sort(w)
		require(t, len(w) == 120)
		got := [4]int{active[returning], w[59], w[113], w[119]}
		want := [4]int{95, 17, 30, 31}
		if returning {
			want = [4]int{94, 17, 30, 32}
		}
		t.Logf("return=%t during arrivals / p50 / p95 / max = %v", returning, got)
		if got != want {
			t.Fatalf("expected %v", want)
		}
	}
}
