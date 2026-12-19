//go:build linux

package parkingeffects

import (
	"context"
	pa "github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
)

// PreStart is a passive authenticated observation before release. It does
// not assert application readiness or grant permission to start a writer.
type PreStart struct {
	Intent                                                                                              Intent
	Challenge, ControlNonce                                                                             string
	PodUID, PodRV, WriterUID, OwnerDigest, MountsDigest, Restore, Session, Return, Reservation, Release string
	OwnerStarted, SafeToBind, Quarantined, WriterAbsent, EnginesAbsent, Readback, Released              bool
	UntilUnixMS                                                                                         int64
}

type sessionKey struct{}
type sessionScope struct {
	ctx    context.Context
	intent Intent
	permit pa.Permit
}

func sessionContext(parent context.Context, i Intent, p pa.Permit) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	q := p
	q.Live = func() bool { return ctx.Err() == nil && p.Live() && ctx.Err() == nil }
	q.Check = func() error {
		if ctx.Err() != nil || p.Check() != nil {
			return errHeld
		}
		return ctx.Err()
	}
	q.Limit = func(ms int64) error {
		if ctx.Err() != nil || p.Limit(ms) != nil {
			return errHeld
		}
		return ctx.Err()
	}
	q.Observe = func() (pa.Witness, error) {
		if ctx.Err() != nil {
			return pa.Witness{}, errHeld
		}
		w, e := p.Observe()
		if ctx.Err() != nil || e != nil {
			return pa.Witness{}, errHeld
		}
		return w, nil
	}
	return context.WithValue(ctx, sessionKey{}, sessionScope{ctx, i, q}), cancel
}

// HeldSession permits fresh checks between a conditional movement and
// publication of its verified result. It cannot dispatch another action,
// consume an approval, renew a deadline or release the successor.
func HeldSession(ctx context.Context, i Intent) (pa.Permit, bool) {
	if ctx == nil || ctx.Err() != nil || i.Stage != "bind" && i.Stage != "use" {
		return pa.Permit{}, false
	}
	s, ok := ctx.Value(sessionKey{}).(sessionScope)
	if !ok || s.intent != i || s.ctx.Err() != nil || !s.permit.Live() {
		return pa.Permit{}, false
	}
	return s.permit, true
}
