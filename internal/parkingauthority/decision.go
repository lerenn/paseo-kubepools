//go:build linux

package parkingauthority

import (
	"context"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

// Projection is private. The decision digest commits to the original
// assignment, retirement scope, operation and continuity guard.
type Projection struct {
	Challenge, Decision, Action, ID, ExpectedRevision, Guard, CycleID, ProjectID string
	TargetWorkspace, BindingSHA256, AssignmentGeneration, BarrierID, IssuerID    string
	SubjectKind, SubjectID, SourceWorkspace                                      string
	ExpiresUnixMS                                                                int64
}
type Grant struct {
	Original                                       Projection
	GrantID, Occurrence, IntakeHead, Holder, Epoch string
}

func (g Grant) operation() parking.Operation {
	p := g.Original
	return parking.Operation{Action: p.Action, ID: p.ID, ExpectedRevision: p.ExpectedRevision}
}

type approval struct {
	Grant     Grant
	Signature string
}

// Both signers attest the exact same live control state while participating
// in the intake exclusion. Changes and revocation must use that lock too.
type control struct {
	Proposal                                                                        Projection
	Enrollment, Head, ControllerLeaf, LeaderEpoch, Guard, Revision, BarrierID       string
	Project, SourceProject, AuthenticatedSubject, AttachedWorkspace                 string
	Current, Exclusive, Eligible, ColdReady, Complete, NoDemand, NoWriter, Explicit bool
	ActorKind, Stage, PreviousReceipt, Inventory, Reservation                       string
	UntilUnixMS                                                                     int64
	Approval                                                                        approval
	Request                                                                         Challenge `json:",omitzero"`
}
type witness struct {
	Control                         control
	HostSignature, CustodySignature string
}

func validTime(ms int64) bool { return ms > 0 && ms <= 9007199254740991 && time.Now().UnixMilli() < ms }
func (t Target) validProjection(p Projection) bool {
	c := t.a
	if !challengeID.MatchString(p.Challenge) || !digest(p.Decision) || !id.MatchString(p.ID) || !digest(p.ExpectedRevision) ||
		!positive(p.Guard) || p.CycleID != c.Cycle || p.ProjectID != c.Project || p.TargetWorkspace != c.Workspace ||
		!positive(p.AssignmentGeneration) || p.AssignmentGeneration != c.Generation || p.BindingSHA256 != c.Binding || !id.MatchString(p.BarrierID) ||
		!id.MatchString(p.SubjectID) || p.ExpiresUnixMS <= 0 || p.ExpiresUnixMS > 9007199254740991 ||
		(p.Action != "park" && p.Action != "requeue") {
		return false
	}

	switch p.SubjectKind {
	case "agent":
		if p.IssuerID != c.AgentIssuer || !id.MatchString(p.SourceWorkspace) {
			return false
		}

	case "human":
		if p.IssuerID != c.HumanIssuer || p.SubjectID != c.HumanSubject || p.SourceWorkspace != "" {
			return false
		}

	default:
		return false
	}
	return true
}
func (t Target) validGrant(a approval) bool {
	g := a.Grant
	if !t.validProjection(g.Original) || !id.MatchString(g.GrantID) || !digest(g.Occurrence) || !digest(g.IntakeHead) || !id.MatchString(g.Holder) || !positive(g.Epoch) {
		return false
	}
	key := t.a.AgentKey
	if g.Original.SubjectKind == "human" {
		key = t.a.HumanKey
	}
	return signature(key, "parking.approval.v1", g, a.Signature)
}

func (x *section) observe(ctx context.Context, stage string, grant *Grant) (control, error) {
	var zero control
	if !x.target.alive() || ctx.Err() != nil || !x.active || !x.pinned() {
		return zero, errHeld
	}
	w, e := x.evidence(ctx)
	if e != nil {
		return zero, errHeld
	}
	c := w.Control
	t := x.target
	if c.Enrollment != t.enrollment || c.Head != x.head || c.ControllerLeaf != t.leaf || !positive(c.LeaderEpoch) ||
		c.Project != t.a.Project || !id.MatchString(c.BarrierID) || !positive(c.Guard) || !x.history.currentRevision(c.Revision) ||
		!c.Current || !c.Exclusive || !c.Complete || !validTime(c.UntilUnixMS) ||
		!signature(t.a.HostKey, "parking.host.v1", c, w.HostSignature) ||
		!signature(t.a.CustodyKey, "parking.custody.v1", c, w.CustodySignature) {
		return zero, errHeld
	}
	x.cut(c.UntilUnixMS)
	if stage != "" {
		g := c.Approval.Grant
		p := g.Original
		if !t.validGrant(c.Approval) || !validTime(p.ExpiresUnixMS) || !c.Eligible || !c.Explicit || !c.NoDemand || !c.NoWriter ||
			!c.ColdReady || !digest(c.Inventory) || !digest(c.Reservation) || c.Stage != stage || p.Guard != c.Guard || p.BarrierID != c.BarrierID ||
			p.SubjectID != c.AuthenticatedSubject || p.SubjectKind != c.ActorKind || p.SourceWorkspace != c.AttachedWorkspace ||
			p.SubjectKind == "agent" && c.SourceProject != t.a.Project || p.SubjectKind == "human" && c.SourceProject != "" ||
			g.Epoch != c.LeaderEpoch || grant != nil && *grant != g {
			return zero, errHeld
		}
		x.cut(p.ExpiresUnixMS)
	}
	// Rolling proofs can shorten an invocation but cannot change its evidence.
	fixed := c
	fixed.UntilUnixMS = 0
	if x.fence != nil {
		fixed.Request = Challenge{}
		fixed.Head = ""
		fixed.PreviousReceipt = ""
		if x.req.Phase == "after-accept" {
			if c.Revision == c.Approval.Grant.Original.ExpectedRevision {
				return zero, errHeld
			}
			fixed.Revision = c.Approval.Grant.Original.ExpectedRevision
		}
		if x.req.Phase == "after-done" && x.fixed != nil {
			fixed.Revision = x.fixed.Revision
		}
	}
	if x.fixed != nil && *x.fixed != fixed {
		return zero, errHeld
	}
	x.fixed = &fixed
	x.proof = w
	if !x.live(ctx) {
		return zero, errHeld
	}
	return c, nil
}
func (x *section) cut(ms int64) {
	if x.until == 0 || ms < x.until {
		x.until = ms
	}
}
func (x *section) veto(ctx context.Context) bool {
	local := func() bool {
		return x.active && x.target.alive() && ctx.Err() == nil && (x.until == 0 || validTime(x.until))
	}
	return local() && (x.fence == nil || x.fence.Live()) && local()
}
func (x *section) live(ctx context.Context) bool {
	return x.until != 0 && x.veto(ctx)
}
