package admissionsim

import (
	"slices"
	"testing"
)

// The provider sees one already-authorized candidate per physical allocation.
// One virtual tick, three priority levels and a scalar resource are examples.
type candidate struct {
	id, eligible, retryAt, priority, units int
	host, pool                             string
	returning                              bool
}

type pool struct {
	name                     string
	size, consecutiveReturns int
}

// Highest aged priority first, then oldest in each class. IDs are stable
// provider sequence numbers. No map iteration order or host clock tiebreaker.
func (p pool) pick(now, limit int, queue []candidate) (candidate, bool) {
	var fresh, back candidate
	best := -1
	for _, c := range queue {
		if c.pool != p.name || c.eligible > now || c.retryAt > now || c.units > limit {
			continue
		}
		rank := min(2, c.priority+(now-c.eligible)/4)
		if rank < best {
			continue
		}
		if rank > best {
			best, fresh, back = rank, candidate{}, candidate{}
		}
		oldest := &fresh
		if c.returning {
			oldest = &back
		}
		if oldest.id == 0 || earlier(c, *oldest) {
			*oldest = c
		}
	}
	switch {
	case best < 0:
		return candidate{}, false
	case fresh.id == 0:
		return back, true
	case back.id == 0 || p.consecutiveReturns >= 2:
		return fresh, true
	case now-fresh.eligible < 8 || earlier(back, fresh):
		return back, true
	default:
		return fresh, true
	}
}

func earlier(a, b candidate) bool {
	return a.eligible < b.eligible || (a.eligible == b.eligible && a.id < b.id)
}

func (p pool) next(now, free int, queue []candidate) (candidate, bool) {
	head, ok := p.pick(now, p.size, queue)
	if !ok || head.units <= free {
		return head, ok
	}
	// Backfill while young. Once aged, let active jobs finish and save
	// space for the winner. Recompute on every eligibility change.
	if now-head.eligible >= 8 {
		return candidate{}, false
	}
	return p.pick(now, free, queue)
}

// Called only on a committed grant. Persist alongside the operation ID.
func (p *pool) granted(c candidate) {
	if c.returning {
		p.consecutiveReturns = min(2, p.consecutiveReturns+1)
	} else {
		p.consecutiveReturns = 0
	}
}

func TestSelection(t *testing.T) {
	p := pool{name: "cpu", size: 4}
	fresh := candidate{1, 0, 0, 0, 1, "west", "cpu", false}
	back := candidate{6, 0, 0, 0, 1, "east", "cpu", true}
	urgent := candidate{3, 1, 0, 2, 1, "east", "cpu", true}
	wrong := candidate{4, 0, 0, 2, 1, "east", "gpu", false}
	huge := candidate{5, 0, 0, 2, 5, "east", "cpu", false}
	q := []candidate{wrong, huge, back, fresh}
	for i := range 3 {
		c, ok := p.next(i, 1, q)
		require(t, ok && c.returning == (i < 2))
		p.granted(c)
		q = slices.DeleteFunc(q, func(x candidate) bool { return x == c })
		back.id++
		q = append(q, back)
	}
	c, ok := p.next(1, 1, []candidate{fresh, urgent})
	require(t, ok && c == urgent)
	// Transient failure with no effect. Back off without replacing eligibility.
	fresh.retryAt = 8
	p.consecutiveReturns = 2
	c, ok = p.next(7, 1, []candidate{fresh, urgent})
	require(t, ok && c == urgent)
	c, ok = p.next(8, 1, []candidate{urgent, fresh})
	require(t, ok && c == fresh && c.eligible == 0)
}

func TestLargeRequestDrainsPool(t *testing.T) {
	p := pool{name: "cpu", size: 4}
	large := candidate{1, 0, 0, 0, 4, "west", "cpu", false}
	small := candidate{2, 0, 0, 0, 1, "east", "cpu", false}
	c, ok := p.next(7, 1, []candidate{large, small})
	require(t, ok && c == small)
	_, ok = p.next(8, 3, []candidate{large, small})
	require(t, !ok)
	c, ok = p.next(9, 4, []candidate{large, small})
	require(t, ok && c == large)
}

type distribution struct{ count, p50, p95, max int }

func summarize(waits []int) distribution {
	slices.Sort(waits)
	n := len(waits)
	return distribution{n, waits[(n*50-1)/100], waits[(n*95-1)/100], waits[n-1]}
}

func TestSustainedMixedDemand(t *testing.T) {
	const arrivals = 120
	p := pool{name: "cpu", size: 4}
	free := p.size
	releases := map[int]int{}
	queue := []candidate{{id: 1, host: "east", pool: p.name, units: 5, priority: 2}} // permanently infeasible
	waits := map[bool][]int{}
	served := map[bool]int{}
	seen := map[int]bool{}
	for now := 0; now < 4*arrivals; now++ {
		free += releases[now]
		if now < arrivals {
			for class := range 2 {
				id := 2 + now*2 + class
				units := 1
				if id%13 == 0 {
					units = 4
				}
				queue = append(queue, candidate{id, now, 0, (now + class) % 3, units,
					[]string{"west", "east"}[(now/3+class)%2], p.name, class == 1})
			}
		}
		for free > 0 {
			c, ok := p.next(now, free, queue)
			if !ok {
				break
			}
			require(t, c.id != 1 && !seen[c.id] && c.units <= free)
			seen[c.id] = true
			p.granted(c)
			free -= c.units
			releases[now+2] += c.units
			queue = slices.DeleteFunc(queue, func(x candidate) bool { return x.id == c.id })
			waits[c.returning] = append(waits[c.returning], now-c.eligible)
			if now < arrivals {
				served[c.returning]++
			}
		}
		if now == arrivals-1 {
			// The entire first cohort must progress while arrivals continue,
			// including low priority and full-pool work from either host.
			for _, c := range queue {
				require(t, c.id == 1 || c.eligible >= arrivals/3)
			}
		}
	}
	require(t, len(queue) == 1 && queue[0].id == 1 && free == p.size)
	for _, returning := range []bool{false, true} {
		stats := summarize(waits[returning])
		t.Logf("returning=%t granted during arrivals=%d total and wait ticks=%+v", returning, served[returning], stats)
		want, active := distribution{120, 17, 30, 31}, 95
		if returning {
			want, active = distribution{120, 17, 30, 32}, 94
		}
		if stats != want || served[returning] != active {
			t.Errorf("want %+v and %d during arrivals", want, active)
		}
	}
}
