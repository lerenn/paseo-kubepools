package preservation

import (
	"maps"
	"sync"
)

// One fake authoritative record per workspace and retirement/return cycle.
// The mutex models an atomic compare-and-commit at the resource owner. All
// controllers use this same record, including after a lost reply. Nothing here
// acts on a pod, submits work, or provides this transaction in production.
type ledger struct {
	mu sync.Mutex
	record
}

type stage string

const (
	resident  stage = "resident"
	sealed    stage = "sealed"
	retiring  stage = "retiring"
	parked    stage = "parked"
	restoring stage = "restoring"
	verified  stage = "verified"
	ready     stage = "ready"
)

type cursor struct {
	At    Cut
	Stage stage
}

type record struct {
	Candidate                          string
	Cursor                             cursor
	Original                           Inventory
	Writer                             string
	Allocations                        int
	HostSealed, Continuous, LateDemand bool
}

func newLedger(at Cut) *ledger {
	return &ledger{record: record{
		Cursor: cursor{at, resident}, Writer: at.PodUID, HostSealed: true, Continuous: true,
	}}
}

// The host must serialize invalidations with retirement. Once late demand
// arrives the old request can never authorize a new allocation or binding.
func (l *ledger) demand() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.LateDemand = true
	l.Cursor.At.Revision++
}

// This authoritative host event is serialized with every transition. Resealing
// cannot exclude writes during a gap. Only a new cycle starts with continuity.
func (l *ledger) barrier(sealed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.HostSealed = sealed
	l.Continuous = l.Continuous && sealed
	l.Cursor.At.Revision++
}

func (l *ledger) read() cursor {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Cursor
}

type retirementProof struct {
	RouteAuthorized, BindingExclusive      bool
	At                                     Cut
	PodGone, WriterStopped, SessionRetired bool
	// One receipt per original physical claim, bound to the old pod and the
	// current fence, proving detachment and continued retention.
	Detached map[string]Evidence[Volume]
}

type event struct {
	Expected        cursor
	Observed        Inventory
	Retirement      retirementProof
	ReturnRequested bool
	NewPodUID       string
}

func (l *ledger) advance(e event) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.Cursor
	if e.Expected != c || !c.At.valid() || !l.HostSealed || !l.Continuous || l.LateDemand {
		return false
	}

	if c.Stage != parked && (e.ReturnRequested || e.NewPodUID != "") {
		return false
	}
	if c.Stage != resident {
		// A new leader may change the epoch, never the subject of this cycle.
		original := l.Original.At
		expected := original.Target
		if c.Stage == restoring || c.Stage == verified {
			if blank(l.Candidate) || l.Candidate == original.PodUID {
				return false
			}
			expected.PodUID = l.Candidate
		}
		if c.At.Target != expected || c.At.Epoch < original.Epoch || c.At.Revision <= original.Revision ||
			!Assess(original, l.Original).AllowsSimulation() {
			return false
		}
	}

	next := c
	switch c.Stage {
	case resident:
		if l.Writer != c.At.PodUID || !Assess(c.At, e.Observed).AllowsSimulation() {
			return false
		}
		l.Original = freeze(e.Observed)
		next.Stage = sealed
	case sealed:
		// Commit intent only under a second, current observation.
		if l.Writer != c.At.PodUID || !l.matches(e.Observed) {
			return false
		}
		next.Stage = retiring
	case retiring:
		if l.Writer != c.At.PodUID || !l.retired(e.Retirement) {
			return false
		}
		l.Writer = ""
		next.Stage = parked
	case parked:
		if !e.ReturnRequested || blank(e.NewPodUID) || e.NewPodUID == c.At.PodUID ||
			l.Writer != "" || l.Allocations != 0 || !l.retired(e.Retirement) {
			return false
		}
		l.Allocations++
		l.Candidate = e.NewPodUID
		next.At.PodUID = e.NewPodUID
		next.Stage = restoring
	case restoring, verified:
		// Recheck after interruption, even if a previous leader verified it.
		if l.Writer != "" || l.Allocations != 1 || !l.matches(e.Observed) {
			return false
		}
		next.Stage = verified
		if c.Stage == verified {
			l.Writer = c.At.PodUID
			next.Stage = ready
		}
	default:
		return false
	}
	next.At.Revision++
	l.Cursor = next
	return true
}

func (l *ledger) retired(p retirementProof) bool {
	return p.At == l.Cursor.At && p.RouteAuthorized && p.BindingExclusive &&
		p.PodGone && p.WriterStopped && p.SessionRetired &&
		same(l.Cursor.At, l.Original.Volumes, p.Detached)
}

func (l *ledger) matches(in Inventory) bool {
	at := l.Cursor.At
	return Assess(at, in).AllowsSimulation() &&
		same(at, l.Original.Volumes, in.Volumes) &&
		same(at, l.Original.Mounts, in.Mounts) &&
		same(at, l.Original.State, in.State)
}

func same[T comparable](at Cut, original, current map[string]Evidence[T]) bool {
	return len(original) > 0 && maps.EqualFunc(original, current, func(a, b Evidence[T]) bool {
		return b.At == at && a.Value == b.Value
	})
}

// Caller-owned maps must never become the authoritative checkpoint.
func freeze(in Inventory) Inventory {
	in.Volumes = maps.Clone(in.Volumes)
	in.Mounts = maps.Clone(in.Mounts)
	in.State = maps.Clone(in.State)
	in.Writers = maps.Clone(in.Writers)
	in.Processes = maps.Clone(in.Processes)
	return in
}
