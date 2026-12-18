//go:build linux

package parkingeffects

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync/atomic"

	pa "github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
)

// Frontier comes from the authenticated producer census and the original
// grant ledger. A missing, contradictory or unresolved entry is an error.
// Spend must conditionally compare the exact frontier, record the attempt
// before consumption and invoke the final veto once at the physical sink.
type Frontier struct {
	Intent                                  Intent
	Challenge, ControlNonce                 string
	Grant                                   pa.Grant
	Settled, Continuous, Eligible, Consumed bool
	UntilUnixMS                             int64
}
type IntakeSource interface {
	owner
	Frontier(context.Context, Intent, pa.Witness, string) (Frontier, error)
	Spend(context.Context, Intent, Frontier, func() bool) error
}
type SessionSource interface {
	owner
	Readback(context.Context, Intent, pa.Witness, string) (Observation, error)
	Bind(context.Context, Intent, Observation, func() bool) error
}
type IntakeReferences struct {
	Snapshot Snapshot
	Source   IntakeSource
}
type ContinuityReferences struct {
	Snapshot Snapshot
	Source   SessionSource
}
type intakeOwner struct {
	*selection
	issuer IntakeSource
}
type sessionOwner struct {
	*selection
	issuer SessionSource
}

func NewIntake(ctx context.Context, r IntakeReferences) (Intake, error) {
	s, e := resolve(ctx, r.Snapshot, r.Source)
	if e != nil {
		return nil, errHeld
	}
	return &intakeOwner{s, r.Source}, nil
}
func NewContinuity(ctx context.Context, r ContinuityReferences) (Continuity, error) {
	s, e := resolve(ctx, r.Snapshot, r.Source)
	if e != nil {
		return nil, errHeld
	}
	return &sessionOwner{s, r.Source}, nil
}

func (s *intakeOwner) read(ctx context.Context, i Intent, v pa.Permit, spent bool) (Frontier, error) {
	var zero Frontier
	p, e := s.pin(ctx, i)
	if e != nil || v.Head != i.Head || v.Grant != i.Grant || v.Stage != i.Stage || v.Inventory != i.Inventory || v.Reservation != i.Reservation ||
		v.PreviousReceipt != i.PreviousReceipt || v.Observe == nil || v.Check == nil || v.Live == nil || v.Limit == nil || v.Limit(p.ExpiresUnixMS) != nil {
		return zero, errHeld
	}
	var raw [32]byte
	if _, e = rand.Read(raw[:]); e != nil {
		return zero, errHeld
	}
	challenge := hex.EncodeToString(raw[:])
	w, e := v.Observe()
	if e != nil || !matches(i, p, w) || !s.live(ctx, p) || !v.Live() {
		return zero, errHeld
	}
	f, e := s.issuer.Frontier(ctx, i, w, challenge)
	if e != nil || f.Intent != i || f.Challenge != challenge || f.ControlNonce != w.Control.Request.Nonce || f.Grant != i.Grant ||
		!f.Settled || !f.Continuous || !f.Eligible || f.Consumed != spent || !current(f.UntilUnixMS) || v.Limit(f.UntilUnixMS) != nil ||
		v.Check() != nil || !s.live(ctx, p) || !v.Live() {
		return zero, errHeld
	}
	return f, nil
}
func (s *intakeOwner) Unspent(ctx context.Context, i Intent, v pa.Permit) (pa.Grant, error) {
	if i.Stage != "capture" || i.Grant.Original.Action != "park" || i.PreviousReceipt != "" {
		return pa.Grant{}, errHeld
	}
	f, e := s.read(ctx, i, v, false)
	return f.Grant, e
}
func (s *intakeOwner) Current(ctx context.Context, i Intent, v pa.Permit) (pa.Grant, error) {
	if i.Stage == "capture" || !digest(i.PreviousReceipt) {
		return pa.Grant{}, errHeld
	}
	f, e := s.read(ctx, i, v, true)
	return f.Grant, e
}
func (s *intakeOwner) Consume(ctx context.Context, i Intent, v pa.Permit) (pa.Grant, error) {
	if !digest(i.PreviousReceipt) || !(i.Stage == "checkpoint" && i.Grant.Original.Action == "park" || i.Stage == "reserve" && i.Grant.Original.Action == "requeue") {
		return pa.Grant{}, errHeld
	}
	f, e := s.read(ctx, i, v, false)
	if e != nil {
		return pa.Grant{}, errHeld
	}
	p := s.pins[i.Assignment]
	var calls atomic.Int32
	var closed, allowed atomic.Bool
	veto := func() bool {
		if closed.Load() || calls.Add(1) != 1 || !s.live(ctx, p) || !current(f.UntilUnixMS) || !v.Live() || ctx.Err() != nil || s.life.Err() != nil || !current(f.UntilUnixMS) || !current(p.ExpiresUnixMS) {
			return false
		}
		allowed.Store(true)
		return !closed.Load()
	}
	e = s.issuer.Spend(ctx, i, f, veto)
	closed.Store(true)
	if e != nil || calls.Load() != 1 || !allowed.Load() || !v.Live() {
		return pa.Grant{}, errHeld
	}
	// Verify a fresh independent positive receipt before handing off.
	return s.Current(ctx, i, v)
}
func (s *sessionOwner) Observe(ctx context.Context, i Intent, w pa.Witness, challenge string) (Observation, error) {
	p, e := s.pin(ctx, i)
	if e != nil || i.Grant.Original.Action != "requeue" || (i.Stage != "bind" && i.Stage != "use") || !digest(challenge) || !matches(i, p, w) {
		return Observation{}, errHeld
	}
	o, e := s.issuer.Readback(ctx, i, w, challenge)
	if e != nil || o.Intent != i || o.Challenge != challenge || o.ControlNonce != w.Control.Request.Nonce ||
		!current(o.UntilUnixMS) || !s.live(ctx, p) {
		return Observation{}, errHeld
	}
	if o.UntilUnixMS > p.ExpiresUnixMS {
		return Observation{}, errHeld
	}
	return o, nil
}
func (s *sessionOwner) Bind(ctx context.Context, i Intent, o Observation, live func() bool) error {
	p, e := s.pin(ctx, i)
	if e != nil || i.Grant.Original.Action != "requeue" || i.Stage != "bind" || o.Intent != i || !o.State.Quarantined ||
		o.State.Restore != i.PreviousReceipt || o.State.Binding != "" || o.State.Native != "" || !digest(o.Challenge) || !digest(o.ControlNonce) ||
		!current(o.UntilUnixMS) || live == nil {
		return errHeld
	}
	var closed atomic.Bool
	veto := func() bool {
		return !closed.Load() && s.live(ctx, p) && current(o.UntilUnixMS) && live() && !closed.Load() && ctx.Err() == nil && s.life.Err() == nil && current(o.UntilUnixMS) && current(p.ExpiresUnixMS)
	}
	e = s.issuer.Bind(ctx, i, o, veto)
	closed.Store(true)
	if e != nil || !current(o.UntilUnixMS) || !s.live(ctx, p) {
		return errHeld
	}
	return nil
}
