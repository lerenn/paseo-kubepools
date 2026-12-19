//go:build linux

package parkingeffects

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync/atomic"
	"time"

	pa "github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
)

// Observe must authenticate a fresh independent read of the original
// session and successor under the held fence. The source must retain the
// physical evidence behind each digest for the next conditional operation.
// Bind compares the exact precondition at the native session owner. It
// calls the supplied veto synchronously once at the conditional write.
// Neither observing nor binding may open quarantine or run work.
type Continuity interface {
	Ready(context.Context, pa.Assignment) error
	Observe(context.Context, Intent, pa.Witness, string) (Observation, error)
	Bind(context.Context, Intent, Observation, func() bool) error
}

// Digests cover the complete original request, retirement, reservation,
// writer incarnation, restoration, and independent native readback.
type State struct {
	Session, Retirement, Return, Writer, Restore string
	Binding, Native                              string
	Quarantined                                  bool
}
type Observation struct {
	Intent                  Intent
	Challenge, ControlNonce string
	State                   State
	UntilUnixMS             int64
}

func receipt(o Observation) string {
	b, e := json.Marshal(o)
	if e != nil {
		return ""
	}
	h := sha256.Sum256(append([]byte("parking.continuity.v1\x00"), b...))
	return hex.EncodeToString(h[:])
}

func (d *Driver) continuity(ctx context.Context, i Intent, p pa.Permit, bound *State) (string, error) {
	ctx, cancel := sessionContext(ctx, i, p)
	defer cancel()
	until := i.Grant.Original.ExpiresUnixMS
	live := func() bool { return ctx.Err() == nil && p.Live() && ctx.Err() == nil && time.Now().UnixMilli() < until }
	read := func() (Observation, error) {
		var zero Observation
		var b [32]byte
		if _, e := rand.Read(b[:]); e != nil {
			return zero, errHeld
		}
		challenge := hex.EncodeToString(b[:])
		w, e := p.Observe()
		c := w.Control
		if e != nil || !live() || c.Head != i.Head || c.Enrollment != i.Enrollment || c.Request.Phase != "after-intent" ||
			c.Stage != i.Stage || !digest(c.Request.Nonce) || c.Approval.Grant != i.Grant || c.Inventory != i.Inventory ||
			c.Reservation != i.Reservation || c.PreviousReceipt != i.PreviousReceipt {
			return zero, errHeld
		}
		o, e := d.d.Continuity.Observe(ctx, i, w, challenge)
		if e != nil || o.Intent != i || o.Challenge != challenge || o.ControlNonce != c.Request.Nonce ||
			o.UntilUnixMS <= 0 || o.UntilUnixMS > 9007199254740991 || p.Limit(o.UntilUnixMS) != nil {
			return zero, errHeld
		}
		until = min(until, o.UntilUnixMS)
		s := o.State
		if !s.Quarantined || !digest(s.Session) || !digest(s.Retirement) || !digest(s.Return) || !digest(s.Writer) ||
			!digest(s.Restore) || p.Check() != nil || !live() {
			return zero, errHeld
		}
		return o, nil
	}
	before, e := read()
	if e != nil {
		return "", errHeld
	}
	switch i.Stage {
	case "bind":
		if before.State.Restore != i.PreviousReceipt || before.State.Binding != "" || before.State.Native != "" || *bound != (State{}) {
			return "", errHeld
		}
		var calls atomic.Int32
		var closed, allowed atomic.Bool
		veto := func() bool {
			if closed.Load() || calls.Add(1) != 1 || !live() {
				return false
			}
			allowed.Store(true)
			return !closed.Load()
		}
		if !d.current(ctx, i, p) || !live() {
			return "", errHeld
		}
		e = d.d.Continuity.Bind(ctx, i, before, veto)
		closed.Store(true)
		if e != nil || calls.Load() != 1 || !allowed.Load() || !live() {
			return "", errHeld
		}
	case "use":
		if before.State != *bound || !digest(bound.Binding) || !digest(bound.Native) {
			return "", errHeld
		}
	default:
		return "", errHeld
	}
	after, e := read()
	if e != nil || after.Challenge == before.Challenge || after.ControlNonce == before.ControlNonce ||
		!digest(after.State.Binding) || !digest(after.State.Native) || after.State.Binding == after.State.Native {
		return "", errHeld
	}
	want := before.State
	if i.Stage == "bind" {
		want.Binding, want.Native = after.State.Binding, after.State.Native
	}
	if after.State != want || !live() {
		return "", errHeld
	}
	*bound = after.State
	return receipt(after), nil
}
