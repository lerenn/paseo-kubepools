//go:build linux

package parkingauthority

import (
	"context"
	"sync"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

// A permit is scoped to one synchronous effect. Check again after blocking
// reads. Live is only the final local veto in the sink's conditional write.
// Neither Live nor an accepted reservation is independent authorization.
type Permit struct {
	Head                                           string
	Grant                                          Grant
	Stage, Inventory, Reservation, PreviousReceipt string
	// Limit adds an independently verified absolute deadline. It only shortens the section.
	Limit   func(int64) error
	Observe func() (Witness, error)
	Check   func() error
	Live    func() bool
}

// WithEffect is for the sole owner of the enrolled intake, in process.
// Nothing in the HTTP handler executes, retries or resumes an effect.
// The consumer must independently validate the physical state and enforce
// the same exclusion and grant in its own final conditional operation.
func (t Target) WithEffect(ctx context.Context, stage string, run func(Permit) (string, error)) error {
	ctx, leave, err := t.enter(ctx)
	if err != nil {
		return errHeld
	}
	defer leave()
	if run == nil || stage == "" {
		return errHeld
	}
	if t.services != nil && (stage == "capture" || stage == "checkpoint") {
		return errHeld
	}
	return t.within(ctx, true, func(x *section) error { return x.effect(ctx, stage, run) })
}

func (x *section) effect(ctx context.Context, stage string, run func(Permit) (string, error)) error {
	x.fixed = nil
	x.req = Challenge{Enrollment: x.target.enrollment, PreviousHead: x.head, Phase: "current"}
	h := x.history
	if h.pending != "" || steps[h.stage] != stage {
		return errHeld
	}
	g := h.active.Grant
	x.req.Stage = stage
	x.req.Operation = g.operation()
	check := func() error {
		c, e := x.observe(ctx, stage, &g)
		if e != nil || c.Approval != h.active || c.PreviousReceipt != h.receipt || c.Inventory != h.inventory || c.Reservation != h.reservation {
			return errHeld
		}
		return nil
	}
	if check() != nil {
		return errHeld
	}
	r := record{Kind: "intent", Stage: stage, Approval: h.active, Inventory: h.inventory, Reservation: h.reservation}
	if x.append(ctx, r) != nil || check() != nil {
		return errHeld
	}
	var mu sync.Mutex
	open, checked, failed := true, false, false
	p := Permit{Head: x.head, Grant: g, Stage: stage, Inventory: h.inventory, Reservation: h.reservation, PreviousReceipt: h.receipt}
	p.Observe = func() (Witness, error) {
		mu.Lock()
		defer mu.Unlock()
		if !open || failed || check() != nil {
			failed = true
			return Witness{}, errHeld
		}
		checked = true
		return x.proof, nil
	}
	observe := p.Observe
	p.Check = func() error { _, e := observe(); return e }
	p.Limit = func(ms int64) error {
		mu.Lock()
		defer mu.Unlock()
		if !open || !checked || failed || !validTime(ms) {
			failed = true
			return errHeld
		}
		x.cut(ms)
		if !x.live(ctx) {
			failed = true
			return errHeld
		}
		return nil
	}
	p.Live = func() bool {
		mu.Lock()
		defer mu.Unlock()
		if !open || !checked || failed {
			return false
		}
		if !x.pinned() || !x.live(ctx) {
			failed = true
			return false
		}
		return true
	}
	receipt, e := func() (string, error) {
		defer func() { mu.Lock(); open = false; mu.Unlock() }()
		return run(p)
	}()
	mu.Lock()
	defer mu.Unlock()
	if e != nil || failed || !checked || !digest(receipt) || check() != nil {
		return errHeld
	}
	r.Kind = "done"
	r.Receipt = receipt
	return x.append(ctx, r)
}

// A held or failed operation is never retried. Return the original decision
// only to the independently authenticated decision channel. Its signed
// challenge must be freshly supplied by the host, never by HTTP.
func (t Target) ReadManualDecision(ctx context.Context, nonce string, op parking.Operation) (Projection, error) {
	ctx, leave, err := t.enter(ctx)
	if err != nil {
		return Projection{}, errHeld
	}
	defer leave()
	var p Projection
	if !challengeID.MatchString(nonce) {
		return p, errHeld
	}
	e := t.within(ctx, false, func(x *section) error {
		x.req.Stage = "projection"
		x.req.Operation = op
		x.req.ProjectionNonce = nonce
		c, e := x.observe(ctx, "", nil)
		if e != nil || c.Stage != "projection" || c.Approval != (approval{}) || c.PreviousReceipt != x.history.receipt ||
			!c.Explicit || !c.Eligible || !c.NoDemand || !c.NoWriter || !c.ColdReady {
			return errHeld
		}
		p = c.Proposal
		if p.Challenge != nonce || !t.validProjection(p) || !validTime(p.ExpiresUnixMS) || p.ExpectedRevision != c.Revision ||
			p.Guard != c.Guard || p.BarrierID != c.BarrierID || p.SubjectID != c.AuthenticatedSubject || p.SubjectKind != c.ActorKind ||
			p.SourceWorkspace != c.AttachedWorkspace || p.SubjectKind == "agent" && c.SourceProject != t.a.Project ||
			p.SubjectKind == "human" && c.SourceProject != "" || (Grant{Original: p}).operation() != op ||
			op.Action == "park" && x.history.stage != "" || op.Action == "requeue" && (x.history.stage != "release" || x.history.park.Grant.Original.ID == op.ID) {
			return errHeld
		}
		x.cut(p.ExpiresUnixMS)
		return nil
	})
	if e != nil {
		return Projection{}, errHeld
	}
	return p, nil
}
