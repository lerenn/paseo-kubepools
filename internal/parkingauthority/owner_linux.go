//go:build linux

package parkingauthority

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"reflect"
	"sync/atomic"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

// The service composition is local to the standalone authority. It is never a request field.
// Start binds the protected decision channel before the public listener.
// Ready verifies the actual suppliers, fencing and conditional consumer.
// Offer hands off the sole accepted action, without waiting for execution.
// On error or loss there is no second offer. Cancel all work at shutdown.
type Services struct {
	Host    Host
	Custody Custody
	Effects Effects
}
type Host interface {
	Start(context.Context, Decisions) error
	Ready(context.Context, Assignment) error
	Within(context.Context, Assignment, func(Fence) error) error
}
type Custody interface {
	Ready(context.Context, Assignment) error
	Sign(context.Context, Assignment, Control) (string, error)
}
type Effects interface {
	Ready(context.Context, Assignment) error
	Offer(context.Context, Accepted) error
}
type Decisions interface {
	ReadManualDecision(ctx context.Context, principal, sandbox, nonce string, op parking.Operation) (Projection, error)
}

// Within must exclude all producers, takeover and revocation across calls.
// Read authenticates the real caller and independent custody evidence.
// Live is a synchronous veto on an already authenticated exclusion.
type Fence interface {
	Read(context.Context, Challenge) (Control, string, error)
	Live() bool
}
type Challenge struct {
	Nonce, Enrollment, Head, PreviousHead, PreviousReceipt, Stage, Phase string
	Operation                                                            parking.Operation
	ProjectionNonce                                                      string
}
type Control = control
type Approval = approval
type Witness = witness

// Step is a scoped, ordered, single-attempt continuation. It exists only
// after positive durable acceptance and independent after-head readback.
type Accepted struct {
	// Park holds one fence through capture verification, checkpoint intent
	// and grant consumption. Each callback receives its own scoped permit.
	Park func(context.Context, func(Permit) (string, error), func(Permit) (string, error)) error
	// Receive one true value after Offer returns successfully. A closed
	// channel without a value means the offer did not complete.
	Ready                                <-chan bool
	Assignment                           Assignment
	Principal, Sandbox, Enrollment, Head string
	Grant                                Grant
	Step                                 func(context.Context, string, func(Permit) (string, error)) error
}

func missing(v any) bool {
	if v == nil {
		return true
	}
	x := reflect.ValueOf(v)
	switch x.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return x.IsNil()
	}
	return false
}
func (p pool) start(ctx context.Context, s Services) error {
	return p.startWith(&lifetime{ctx: ctx}, s)
}
func (p pool) startWith(life *lifetime, s Services) error {
	ctx := life.ctx
	bound := s.Host != nil || s.Custody != nil || s.Effects != nil
	if (p.accept || bound) && (missing(s.Host) || missing(s.Custody) || missing(s.Effects)) {
		return errHeld
	}
	if owner, ok := s.Effects.(interface{ BoundCustody() Custody }); ok {
		shared := owner.BoundCustody()
		if missing(shared) || !reflect.ValueOf(shared).Comparable() || shared != s.Custody {
			return errHeld
		}
	}
	for key, t := range p.targets {
		t.life = life
		p.targets[key] = t
		if bound {
			if s.Host.Ready(ctx, t.a) != nil || s.Custody.Ready(ctx, t.a) != nil || s.Effects.Ready(ctx, t.a) != nil {
				return errHeld
			}
			t.services = &s
			p.targets[key] = t
		}
		if t.within(ctx, false, func(x *section) error { x.req.Stage = "startup"; _, e := x.observe(ctx, "", nil); return e }) != nil {
			return errHeld
		}
	}
	if bound && s.Host.Start(ctx, decisionReader{p}) != nil {
		return errHeld
	}
	return ctx.Err()
}

type decisionReader struct{ p pool }

func (d decisionReader) ReadManualDecision(ctx context.Context, principal, sandbox, nonce string, op parking.Operation) (Projection, error) {
	t, ok := d.p.targets[pair{principal, sandbox}]
	if !ok || !t.accept {
		return Projection{}, errHeld
	}
	return t.ReadManualDecision(ctx, nonce, op)
}

func (x *section) held(ctx context.Context, fn func(*section) error) error {
	if x.target.services == nil {
		return fn(x)
	}
	var calls atomic.Int32
	var closed, success atomic.Bool
	e := x.target.services.Host.Within(ctx, x.target.a, func(f Fence) error {
		if calls.Add(1) != 1 || closed.Load() || missing(f) || !f.Live() || !x.target.alive() || ctx.Err() != nil {
			return errHeld
		}
		x.fence = f
		defer func() { x.fence = nil }()
		if fn(x) != nil || !x.pinned() || !x.live(ctx) || closed.Load() {
			return errHeld
		}
		success.Store(true)
		return nil
	})
	closed.Store(true)
	if e != nil || calls.Load() != 1 || !success.Load() {
		return errHeld
	}
	return nil
}

func (x *section) evidence(ctx context.Context) (Witness, error) {
	if x.fence == nil {
		b, e := x.read("current", 32768)
		var w Witness
		if e != nil || !strict(b, &w) || w.Control.Request != (Challenge{}) {
			return Witness{}, errHeld
		}
		return w, nil
	}
	if !x.veto(ctx) {
		return Witness{}, errHeld
	}
	var raw [32]byte
	if _, e := rand.Read(raw[:]); e != nil {
		return Witness{}, errHeld
	}
	q := x.req
	q.Nonce = hex.EncodeToString(raw[:])
	q.Head = x.head
	q.PreviousReceipt = x.history.receipt
	c, host, e := x.fence.Read(ctx, q)
	if e != nil || c.Request != q || c.Stage != q.Stage || c.PreviousReceipt != q.PreviousReceipt ||
		!signature(x.target.a.HostKey, "parking.host.v1", c, host) || !x.veto(ctx) || ctx.Err() != nil {
		return Witness{}, errHeld
	}
	custody, e := x.countersign(ctx, c, host)
	if e != nil || !x.veto(ctx) || ctx.Err() != nil {
		return Witness{}, errHeld
	}
	return Witness{c, host, custody}, nil
}

func (t Target) acceptance(g Grant, head string, ready chan bool, allowed *atomic.Bool) Accepted {
	a := Accepted{Ready: ready, Assignment: t.a, Principal: t.pair.principal, Sandbox: t.pair.sandbox, Enrollment: t.enrollment, Head: head, Grant: g}
	next := steps[g.Original.Action]
	var entered atomic.Bool
	guard := func(run func(Permit) (string, error)) func(Permit) (string, error) {
		return func(p Permit) (string, error) {
			if !t.alive() || p.Grant != g || p.Check() != nil || !p.Live() {
				return "", errHeld
			}
			return run(p)
		}
	}
	if g.Original.Action == "park" {
		a.Park = func(ctx context.Context, capture, checkpoint func(Permit) (string, error)) error {
			if !t.alive() || !allowed.Load() || !entered.CompareAndSwap(false, true) {
				return errHeld
			}
			defer entered.Store(false)
			ctx, leave, e := t.enter(ctx)
			if e != nil {
				return errHeld
			}
			defer leave()
			if next != "capture" || capture == nil || checkpoint == nil {
				return errHeld
			}
			next = ""
			e = t.within(ctx, true, func(x *section) error {
				if x.head != head || x.history.active.Grant != g || x.effect(ctx, "capture", guard(capture)) != nil || !x.live(ctx) {
					return errHeld
				}
				return x.effect(ctx, "checkpoint", guard(checkpoint))
			})
			if e != nil {
				return errHeld
			}
			next = steps["checkpoint"]
			return nil
		}
	}
	a.Step = func(ctx context.Context, stage string, run func(Permit) (string, error)) error {
		if !t.alive() || !allowed.Load() || !entered.CompareAndSwap(false, true) {
			return errHeld
		}
		defer entered.Store(false)
		if next == "" || stage == "capture" || stage == "checkpoint" || stage != next || run == nil {
			return errHeld
		}
		next = ""
		e := t.WithEffect(ctx, stage, guard(run))
		if e != nil {
			return errHeld
		}
		next = steps[stage]
		return nil
	}
	return a
}

type hostKey struct{}
type checkedHost struct {
	c         Control
	signature string
	live      func() bool
	closed    atomic.Bool
}

// HeldHost is available only inside the synchronous Custody.Sign call.
// The signer must independently authenticate the current held state and
// compare this exact signed response to its own observations.
func HeldHost(ctx context.Context) (Control, string, bool) {
	if ctx == nil || ctx.Err() != nil {
		return Control{}, "", false
	}
	v, ok := ctx.Value(hostKey{}).(*checkedHost)
	if !ok || v.closed.Load() || !v.live() || v.closed.Load() {
		return Control{}, "", false
	}
	return v.c, v.signature, true
}
func (x *section) countersign(ctx context.Context, c Control, sig string) (string, error) {
	if !x.history.currentRevision(c.Revision) || !validTime(c.UntilUnixMS) || c.Head != x.head || c.Enrollment != x.target.enrollment || c.ControllerLeaf != x.target.leaf {
		return "", errHeld
	}
	x.cut(c.UntilUnixMS)
	if c.Approval != (Approval{}) {
		if !x.target.validGrant(c.Approval) || !validTime(c.Approval.Grant.Original.ExpiresUnixMS) {
			return "", errHeld
		}
		x.cut(c.Approval.Grant.Original.ExpiresUnixMS)
	}
	until, live := x.until, x.fence.Live
	v := &checkedHost{c: c, signature: sig, live: func() bool {
		local := func() bool { return x.target.alive() && ctx.Err() == nil && validTime(until) }
		return local() && live() && local()
	}}
	defer v.closed.Store(true)
	if !v.live() {
		return "", errHeld
	}
	return x.target.services.Custody.Sign(context.WithValue(ctx, hostKey{}, v), x.target.a, c)
}
