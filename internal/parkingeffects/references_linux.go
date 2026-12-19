//go:build linux

package parkingeffects

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/gateway"
	pa "github.com/lerenn/paseo-kubernetes-sandboxes/internal/parkingauthority"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

// Original and Snapshot are immutable authenticated factory inputs. The
// order and original bytes are part of the signed generation. No request,
// discovered path or runtime fallback can add an assignment.
type Original struct {
	Assignment                                   pa.Assignment
	Service, Sandbox, ControllerLeaf, Enrollment string
	BindingBytes                                 []byte
}
type Selectors struct{ Enrollment, Intake, Session string }
type Snapshot struct {
	Generation, HostID string
	ExpiresUnixMS      int64
	Originals          []Original
	Selectors          []Selectors
}
type Pin struct {
	Assignment                                   pa.Assignment
	Service, Sandbox, ControllerLeaf, Enrollment string
	Generation, HostID                           string
	ExpiresUnixMS                                int64
	Selectors                                    Selectors
}

// Each source must check the independent identity of its own protected
// connection against the complete pin, including the selector and expiry.
// Live is a synchronous revocation veto under the existing exclusion.
type owner interface {
	Ready(context.Context, Pin) error
	Live(Pin) bool
}
type selection struct {
	life   context.Context
	pins   map[pa.Assignment]Pin
	source owner
}

func hashBytes(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func decimal(s string) bool {
	v, e := strconv.ParseUint(s, 10, 64)
	return e == nil && v != 0 && strconv.FormatUint(v, 10) == s
}
func current(ms int64) bool { return ms > time.Now().UnixMilli() && ms <= 9007199254740991 }
func resolve(ctx context.Context, s Snapshot, source owner) (*selection, error) {
	if missing(ctx) || ctx.Err() != nil || missing(source) || !current(s.ExpiresUnixMS) || !decimal(s.Generation) || !digest(s.HostID) ||
		len(s.Originals) < 1 || len(s.Originals) > 4096 || len(s.Selectors) != len(s.Originals) {
		return nil, errHeld
	}
	sel := &selection{ctx, make(map[pa.Assignment]Pin), source}
	seen := map[string]bool{}
	for n, o := range s.Originals {
		a, q := o.Assignment, s.Selectors[n]
		if len(o.BindingBytes) < 1 || len(o.BindingBytes) > 65536 || hashBytes(o.BindingBytes) != a.Binding || !decimal(a.Generation) ||
			o.Service == "" || o.Service != s.Originals[0].Service || !digest(o.ControllerLeaf) || o.ControllerLeaf != s.Originals[0].ControllerLeaf ||
			!digest(o.Enrollment) || q.Enrollment != o.Enrollment || !digest(q.Intake) || !digest(q.Session) || q.Intake == q.Session {
			return nil, errHeld
		}
		route := gateway.WorkspaceKey(a.FrontPrincipal, a.Workspace)
		component, ok := strings.CutPrefix(gateway.SandboxPath(route, a.Alias), "/v1/sandboxes/")
		if !ok || podspec.SandboxName(a.Principal, component, o.Service) != o.Sandbox {
			return nil, errHeld
		}
		raw, e := json.Marshal([]any{"parking.enrollment.v1", o.Service, o.Sandbox, a})
		if e != nil || hashBytes(raw) != o.Enrollment {
			return nil, errHeld
		}
		for _, id := range []string{"route:" + route, "target:" + a.Principal + ":" + o.Sandbox, "ledger:" + a.LedgerID, "dir:" + a.Directory,
			"file:" + a.Device + ":" + a.Inode, "selector:" + q.Intake, "selector:" + q.Session} {
			if seen[id] {
				return nil, errHeld
			}
			seen[id] = true
		}
		sel.pins[a] = Pin{a, o.Service, o.Sandbox, o.ControllerLeaf, o.Enrollment, s.Generation, s.HostID, s.ExpiresUnixMS, q}
	}
	raw, e := json.Marshal(struct {
		ExpiresUnixMS int64
		Originals     []Original
	}{s.ExpiresUnixMS, s.Originals})
	if e != nil || hashBytes(append([]byte("parking.host.references.v1\x00"), raw...)) != s.HostID || ctx.Err() != nil || !current(s.ExpiresUnixMS) {
		return nil, errHeld
	}
	return sel, nil
}

func (s *selection) live(ctx context.Context, p Pin) bool {
	return ctx.Err() == nil && s.life.Err() == nil && current(p.ExpiresUnixMS) && s.source.Live(p) && s.life.Err() == nil && ctx.Err() == nil && current(p.ExpiresUnixMS)
}
func (s *selection) Ready(ctx context.Context, a pa.Assignment) error {
	p, ok := s.pins[a]
	if !ok || ctx.Err() != nil || s.life.Err() != nil || !current(p.ExpiresUnixMS) || s.source.Ready(ctx, p) != nil || !s.live(ctx, p) {
		return errHeld
	}
	return nil
}
func (s *selection) pin(ctx context.Context, i Intent) (Pin, error) {
	p, ok := s.pins[i.Assignment]
	if !ok || !s.live(ctx, p) || i.Enrollment != p.Enrollment || i.Principal != p.Assignment.Principal || i.Sandbox != p.Sandbox ||
		!digest(i.Head) || !digest(i.Acceptance) || i.Head == i.Acceptance || !digest(i.Inventory) || !digest(i.Reservation) ||
		i.Grant.Original.BindingSHA256 != p.Assignment.Binding || i.Grant.Original.AssignmentGeneration != p.Assignment.Generation ||
		!current(i.Grant.Original.ExpiresUnixMS) {
		return Pin{}, errHeld
	}
	return p, nil
}
func matches(i Intent, p Pin, w pa.Witness) bool {
	c := w.Control
	q := c.Request
	op := i.Grant.Original
	return c.Head == i.Head && c.Enrollment == p.Enrollment && c.ControllerLeaf == p.ControllerLeaf && c.Approval.Grant == i.Grant &&
		c.Stage == i.Stage && c.Inventory == i.Inventory && c.Reservation == i.Reservation && c.PreviousReceipt == i.PreviousReceipt &&
		q.Phase == "after-intent" && q.Head == i.Head && q.Stage == i.Stage && q.Enrollment == i.Enrollment && q.PreviousReceipt == i.PreviousReceipt &&
		q.Operation.Action == op.Action && q.Operation.ID == op.ID && q.Operation.ExpectedRevision == op.ExpectedRevision &&
		digest(q.Nonce) && current(c.UntilUnixMS) && c.UntilUnixMS <= p.ExpiresUnixMS && w.HostSignature != "" && w.CustodySignature != ""
}
