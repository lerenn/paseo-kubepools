//go:build linux

// Package parkingeffects consumes a single live acceptance. It does not
// recover work from storage, accept network requests or schedule retries.
package parkingeffects

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"sync"
	"time"

	pa "github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
)

var errHeld = errors.New("parking effect unavailable")

// Step runs synchronously under the authority's original exclusion. The
// supplier must authenticate its own plan and peers, recheck after reads,
// apply at most once with the final local veto, and independently observe
// the exact physical result. A failed or ambiguous result is terminal.
type Provider interface {
	Ready(context.Context, pa.Assignment) error
	Step(context.Context, pa.Accepted, pa.Permit) (string, error)
}
type Custody interface {
	Provider
	pa.Custody
}

type Intent struct {
	Assignment                                       pa.Assignment
	Principal, Sandbox, Enrollment, Acceptance, Head string
	Grant                                            pa.Grant
	Stage, Inventory, Reservation, PreviousReceipt   string
}

// Intake uses the existing exclusion and original grant ledger. Consume
// conditionally spends once. Current must independently re-read that
// exact resolved receipt and current producer frontier. Neither opens a
// new exclusion. Uncertainty, stale leadership or revocation fails closed.
type Intake interface {
	// Unspent verifies the original candidate under continuous exclusion.
	// It must reject any prior checkpoint intent, spend or uncertainty.
	Unspent(context.Context, Intent, pa.Permit) (pa.Grant, error)
	Ready(context.Context, pa.Assignment) error
	Consume(context.Context, Intent, pa.Permit) (pa.Grant, error)
	Current(context.Context, Intent, pa.Permit) (pa.Grant, error)
}
type Dependencies struct {
	Kube       Provider
	Custody    Custody
	Intake     Intake
	Continuity Continuity
}
type Driver struct {
	mu       sync.Mutex
	pending  sync.WaitGroup
	cancel   context.CancelFunc
	lifetime context.Context
	d        Dependencies
}

var _ pa.Effects = (*Driver)(nil)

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
func New(ctx context.Context, d Dependencies) (*Driver, error) {
	if missing(ctx) || ctx.Err() != nil || missing(d.Kube) || missing(d.Custody) || missing(d.Intake) || missing(d.Continuity) {
		return nil, errHeld
	}
	life, cancel := context.WithCancel(ctx)
	return &Driver{lifetime: life, cancel: cancel, d: d}, nil
}

// BoundCustody lets the authority reject inconsistent compositions.
func (d *Driver) BoundCustody() pa.Custody { return d.d.Custody }

func (d *Driver) Ready(ctx context.Context, a pa.Assignment) error {
	// The authority validates the same custody instance before this call.
	if d == nil || d.lifetime == nil || d.lifetime.Err() != nil || ctx.Err() != nil ||
		d.d.Intake.Ready(ctx, a) != nil || d.d.Kube.Ready(ctx, a) != nil || d.d.Continuity.Ready(ctx, a) != nil || d.lifetime.Err() != nil {
		return errHeld
	}
	return ctx.Err()
}
func digest(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == 32 && hex.EncodeToString(b) == s && s != strings.Repeat("0", 64)
}
func stages(action string) []string {
	switch action {
	case "park":
		return []string{"capture", "checkpoint", "retire", "release"}
	case "requeue":
		return []string{"reserve", "provision", "create", "restore", "bind", "use", "settle"}
	}
	return nil
}

// Offer transfers the capability before returning. Only the authority can
// arm the worker. Cancellation of the HTTP request is not a second signal.
func (d *Driver) Offer(ctx context.Context, a pa.Accepted) error {
	if d == nil || d.lifetime == nil || d.lifetime.Err() != nil || ctx.Err() != nil || a.Ready == nil || a.Step == nil || (a.Park != nil) != (a.Grant.Original.Action == "park") ||
		!digest(a.Enrollment) || !digest(a.Head) || a.Head == a.Enrollment || a.Principal != a.Assignment.Principal || a.Sandbox == "" ||
		stages(a.Grant.Original.Action) == nil || a.Grant.Original.ExpiresUnixMS <= time.Now().UnixMilli() {
		return errHeld
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lifetime.Err() != nil || ctx.Err() != nil {
		return errHeld
	}
	d.pending.Add(1)
	go func() { defer d.pending.Done(); d.run(a) }()
	return nil
}

func (d *Driver) run(a pa.Accepted) {
	ctx, cancel := context.WithDeadline(d.lifetime, time.UnixMilli(a.Grant.Original.ExpiresUnixMS))
	defer cancel()
	select {
	case <-ctx.Done():
		return
	case armed, ok := <-a.Ready:
		if !ok || !armed {
			return
		}
	}
	// No supplier ever receives the dispatcher or the arming channel.
	park, step := a.Park, a.Step
	a.Park = nil
	a.Step = nil
	a.Ready = nil
	var previous, inventory, reservation string
	var bound State
	callback := func(stage string) func(pa.Permit) (string, error) {
		return func(p pa.Permit) (string, error) {
			var result string
			if ctx.Err() != nil || p.Stage != stage || p.Grant != a.Grant || !digest(p.Head) || p.Head == a.Head ||
				p.Limit == nil || p.Live == nil || p.Observe == nil || p.Check == nil || !digest(p.Inventory) || !digest(p.Reservation) ||
				previous != "" && (p.PreviousReceipt != previous || p.Inventory != inventory || p.Reservation != reservation) ||
				stage == "capture" && p.PreviousReceipt != "" || stage != "capture" && !digest(p.PreviousReceipt) {
				return "", errHeld
			}
			i := Intent{a.Assignment, a.Principal, a.Sandbox, a.Enrollment, a.Head, p.Head, p.Grant, stage, p.Inventory, p.Reservation, p.PreviousReceipt}
			if previous == "" {
				inventory, reservation = i.Inventory, i.Reservation
			}
			if stage == "checkpoint" || stage == "reserve" {
				if p.Check() != nil || !p.Live() {
					return "", errHeld
				}
				g, e := d.d.Intake.Consume(ctx, i, p)
				if e != nil || g != i.Grant {
					return "", errHeld
				}
			}
			if !d.current(ctx, i, p) {
				return "", errHeld
			}
			var e error
			switch stage {
			case "capture", "checkpoint", "restore":
				result, e = d.d.Custody.Step(ctx, a, p)
			case "retire", "release", "reserve", "provision", "create", "settle":
				result, e = d.d.Kube.Step(ctx, a, p)
			case "bind", "use":
				result, e = d.continuity(ctx, i, p, &bound)
			default:
				return "", errHeld
			}
			if e != nil || !digest(result) || result == i.PreviousReceipt || !d.current(ctx, i, p) {
				return "", errHeld
			}
			previous = result
			return result, nil
		}
	}
	order := stages(a.Grant.Original.Action)
	if a.Grant.Original.Action == "park" {
		if park == nil || ctx.Err() != nil || park(ctx, callback("capture"), callback("checkpoint")) != nil {
			return
		}
		order = order[2:]
	}
	for _, stage := range order {
		if ctx.Err() != nil || step(ctx, stage, callback(stage)) != nil {
			return
		}
	}
}

func (d *Driver) current(ctx context.Context, i Intent, p pa.Permit) bool {
	if ctx.Err() != nil || p.Check() != nil || !p.Live() {
		return false
	}
	read := d.d.Intake.Current
	if i.Stage == "capture" {
		read = d.d.Intake.Unspent
	}
	g, e := read(ctx, i, p)
	return e == nil && g == i.Grant && ctx.Err() == nil && p.Check() == nil && p.Live()
}

// Close cancels waiting workers and waits for every running callback.
// The factory retains the underlying providers until the driver drains.
func (d *Driver) Close() error {
	if d == nil || d.cancel == nil {
		return errHeld
	}
	d.mu.Lock()
	d.cancel()
	d.mu.Unlock()
	d.pending.Wait()
	return nil
}
