//go:build linux

package parkingauthority

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

// A pre-enrolled local file belongs to one authority and one birth. No
// create, truncate, repair, reassignment, distributed lock or failover.
const maxJournal = 1 << 20

// One enrollment, two accepts and eleven distinct intent/result pairs.
const maxLines = 1 + 2 + 2*11

type record struct {
	Proof                                               Witness `json:",omitzero"`
	Prior, Kind, Stage, Receipt, Inventory, Reservation string
	Approval                                            approval
}
type history struct {
	park, back                                      approval
	active                                          approval
	stage, pending, receipt, inventory, reservation string
}

var steps = map[string]string{
	"park": "capture", "capture": "checkpoint", "checkpoint": "retire", "retire": "release",
	"requeue": "reserve", "reserve": "provision", "provision": "create",
	"create": "restore", "restore": "bind", "bind": "use", "use": "settle",
}

// Revisions are opaque. Both issuers must authenticate the revision of
// the exact challenged head. Reject a consumed revision forever, including
// on a new process or a different action within this enrollment.
func (h history) currentRevision(v string) bool {
	return digest(v) && v != h.park.Grant.Original.ExpectedRevision && v != h.back.Grant.Original.ExpectedRevision
}

func (h *history) apply(t Target, r record) bool {
	if !digest(r.Inventory) || !digest(r.Reservation) {
		return false
	}
	g := r.Approval.Grant
	if t.services != nil || r.Proof != (Witness{}) {
		w := r.Proof
		c := w.Control
		if !h.currentRevision(c.Revision) || c.PreviousReceipt != h.receipt || c.Request.PreviousReceipt != h.receipt ||
			c.Request.Enrollment != t.enrollment || c.Request.Stage != r.Stage || c.ControllerLeaf != t.leaf ||
			r.Kind == "accept" && c.Revision != g.Original.ExpectedRevision ||
			r.Kind == "done" && c.Request.Phase != "after-intent" || r.Kind != "done" && c.Request.Phase != "current" ||
			c.Head != r.Prior || c.Request.Head != r.Prior || c.Enrollment != t.enrollment || c.Stage != r.Stage || c.Request.Operation != g.operation() ||
			!digest(c.Request.Nonce) || c.Approval != r.Approval || c.Inventory != r.Inventory || c.Reservation != r.Reservation ||
			!signature(t.a.HostKey, "parking.host.v1", c, w.HostSignature) || !signature(t.a.CustodyKey, "parking.custody.v1", c, w.CustodySignature) {
			return false
		}
	}
	switch r.Kind {
	case "accept":
		if h.pending != "" || r.Receipt != "" || !t.validGrant(r.Approval) || r.Stage != g.Original.Action {
			return false
		}
		if r.Stage == "park" {
			if h.stage != "" {
				return false
			}
			h.park = r.Approval
		} else {
			p := h.park.Grant
			if h.stage != "release" || p.Original.ID == g.Original.ID || p.GrantID == g.GrantID ||
				p.Occurrence == g.Occurrence || p.Original.Decision == g.Original.Decision || p.Original.BarrierID != g.Original.BarrierID ||
				h.inventory != r.Inventory {
				return false
			}
			h.back = r.Approval
		}
		h.active = r.Approval
		h.stage = r.Stage
		h.inventory = r.Inventory
		h.reservation = r.Reservation
	case "intent", "done":
		if h.active != r.Approval || r.Stage == "" || steps[h.stage] != r.Stage || h.inventory != r.Inventory || h.reservation != r.Reservation {
			return false
		}
		if r.Kind == "intent" {
			if h.pending != "" || r.Receipt != "" {
				return false
			}
			h.pending = r.Stage
		} else {
			if h.pending != r.Stage || !digest(r.Receipt) || r.Receipt == h.receipt {
				return false
			}
			h.pending = ""
			h.stage = r.Stage
			h.receipt = r.Receipt
		}
	default:
		return false
	}
	return true
}

type section struct {
	proof Witness
	fence Fence
	req   Challenge

	target    Target
	dir, file *os.File
	raw       []byte
	head      string
	history   history
	active    bool
	until     int64
	fixed     *control
}

func owned(f *os.File, dir bool) bool {
	s, e := f.Stat()
	if e != nil {
		return false
	}
	st, ok := s.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) || st.Gid != uint32(os.Getegid()) {
		return false
	}
	if dir {
		return s.Mode() == os.ModeDir|0700
	}
	return s.Mode() == 0600 && st.Nlink == 1
}
func (t Target) open() (dir *os.File, err error) {
	path := t.a.Directory
	actual, e := filepath.EvalSymlinks(path)
	if e != nil || actual != path {
		return nil, errHeld
	}
	d, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if e != nil {
		return nil, errHeld
	}
	var fs syscall.Statfs_t
	if !owned(d, true) || syscall.Fstatfs(int(d.Fd()), &fs) != nil || fs.Type == 0x6969 || fs.Type == 0xff534d42 {
		d.Close()
		return nil, errHeld
	}
	return d, nil
}
func local(dir *os.File, name string, flags int) (*os.File, error) {
	fd, e := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, errHeld
	}
	f := os.NewFile(uintptr(fd), name)
	if !owned(f, false) {
		f.Close()
		return nil, errHeld
	}
	return f, nil
}
func readAll(f *os.File, n int64) ([]byte, error) {
	b, e := io.ReadAll(io.NewSectionReader(f, 0, n+1))
	if e != nil || len(b) == 0 || int64(len(b)) > n {
		return nil, errHeld
	}
	return b, nil
}
func (x *section) read(name string, n int64) ([]byte, error) {
	f, e := local(x.dir, name, os.O_RDONLY)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	return readAll(f, n)
}
func (x *section) pinned() bool {
	var st syscall.Stat_t
	if !x.target.alive() || !x.active || !owned(x.file, false) || syscall.Fstat(int(x.file.Fd()), &st) != nil ||
		strconv.FormatUint(uint64(st.Dev), 10) != x.target.a.Device || strconv.FormatUint(st.Ino, 10) != x.target.a.Inode {
		return false
	}
	d, e := x.target.open()
	if e != nil {
		return false
	}
	defer d.Close()
	here, e := d.Stat()
	old, err := x.dir.Stat()
	if e != nil || err != nil || !os.SameFile(here, old) {
		return false
	}
	check, e := local(d, "intake", os.O_RDONLY)
	if e != nil {
		return false
	}
	defer check.Close()
	a, e := check.Stat()
	b, err := x.file.Stat()
	if e != nil || err != nil || !os.SameFile(a, b) {
		return false
	}
	// The original canonical bytes belong to the enrollment issuer. Never
	// infer or re-serialize them from a physical route or operation.
	binding, err := x.read("binding", 65536)
	if err != nil || hash(binding) != x.target.a.Binding {
		return false
	}
	data, e := readAll(check, maxJournal)
	return e == nil && bytes.Equal(data, x.raw)
}
func (t Target) within(ctx context.Context, write bool, fn func(*section) error) error {
	if !t.alive() || ctx.Err() != nil || write && !t.accept {
		return errHeld
	}
	d, e := t.open()
	if e != nil {
		return errHeld
	}
	defer d.Close()
	flags := os.O_RDONLY
	if write {
		flags = os.O_RDWR | os.O_APPEND
	}
	f, e := local(d, "intake", flags)
	if e != nil {
		return errHeld
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errHeld
	}
	b, e := readAll(f, maxJournal)
	if e != nil || b[len(b)-1] != '\n' {
		return errHeld
	}
	lines := bytes.Split(b[:len(b)-1], []byte{'\n'})
	if string(lines[0]) != t.enrollment || len(lines) > maxLines {
		return errHeld
	}
	x := &section{target: t, dir: d, file: f, raw: b, active: true, head: t.enrollment}
	defer func() { x.active = false }()
	for _, line := range lines[1:] {
		var r record
		if !strict(line, &r) || !bytes.Equal(line, encoded(r)) || r.Prior != x.head || !x.history.apply(t, r) {
			return errHeld
		}
		x.head = hash(line)
	}
	if !x.pinned() || ctx.Err() != nil {
		return errHeld
	}
	x.req = Challenge{Enrollment: t.enrollment, PreviousHead: x.head, Phase: "current"}
	if err := x.held(ctx, fn); err != nil {
		return err
	}
	if !x.pinned() || ctx.Err() != nil || x.until != 0 && !x.live(ctx) {
		return errHeld
	}
	return nil
}
func (x *section) append(ctx context.Context, r record) error {
	// Advance the challenge only after syncing both the record and directory.
	if x.fence != nil {
		r.Proof = x.proof
	}
	next := x.history
	r.Prior = x.head
	if r.Kind == "done" {
		pieces := bytes.Split(x.raw[:len(x.raw)-1], []byte{'\n'})
		r.Prior = hash(pieces[len(pieces)-1])
	}
	if !next.apply(x.target, r) {
		return errHeld
	}
	b := append(encoded(r), '\n')
	if bytes.Count(x.raw, []byte{'\n'}) >= maxLines || len(x.raw)+len(b) > maxJournal || !x.pinned() || !x.live(ctx) {
		return errHeld
	}
	n, e := x.file.Write(b)
	if e != nil || n != len(b) || x.file.Sync() != nil || x.dir.Sync() != nil {
		return errHeld
	}
	x.raw = append(x.raw, b...)
	x.history = next
	if x.fence != nil {
		x.head = hash(b[:len(b)-1])
		x.req.Phase = "after-" + r.Kind
		if _, e := x.observe(ctx, x.req.Stage, &r.Approval.Grant); e != nil {
			return errHeld
		}
	}
	if !x.pinned() || !x.live(ctx) {
		return errHeld
	}
	return nil
}

func (t Target) Apply(ctx context.Context, op parking.Operation) error {
	ctx, leave, err := t.enter(ctx)
	if err != nil {
		return errHeld
	}
	defer leave()
	var result Accepted
	ready := make(chan bool, 1)
	defer close(ready)
	var allowed atomic.Bool
	e := t.within(ctx, true, func(x *section) error {
		x.req.Stage = op.Action
		x.req.Operation = op
		c, e := x.observe(ctx, op.Action, nil)
		if e != nil || c.Approval.Grant.operation() != op || c.Revision != op.ExpectedRevision || c.PreviousReceipt != x.history.receipt {
			return errHeld
		}
		if _, e = x.observe(ctx, op.Action, &c.Approval.Grant); e != nil {
			return errHeld
		}
		if x.append(ctx, record{Kind: "accept", Stage: op.Action, Approval: c.Approval, Inventory: c.Inventory, Reservation: c.Reservation}) != nil {
			return errHeld
		}
		result = t.acceptance(c.Approval.Grant, x.head, ready, &allowed)
		return nil
	})
	if e != nil || ctx.Err() != nil {
		return errHeld
	}
	if t.services != nil {
		if !t.alive() || t.services.Effects.Offer(ctx, result) != nil || !t.alive() || ctx.Err() != nil {
			return errHeld
		}
		allowed.Store(true)
		ready <- true
	}
	return nil
}

// Lookup never advances admission, attempts, spend or completion.
func (t Target) Lookup(ctx context.Context, operationID string) (parking.Snapshot, error) {
	ctx, leave, err := t.enter(ctx)
	if err != nil {
		return parking.Snapshot{}, errHeld
	}
	defer leave()
	var s parking.Snapshot
	e := t.within(ctx, false, func(x *section) error {
		x.req.Stage = "status"
		x.req.Operation.ID = operationID
		c, e := x.observe(ctx, "", nil)
		h := x.history
		if e != nil || h.pending != "" || c.PreviousReceipt != h.receipt {
			return errHeld
		}
		s = parking.Snapshot{Principal: t.pair.principal, Sandbox: t.pair.sandbox, Profile: t.a.Profile, Revision: c.Revision}
		allow := operationID == "" && t.accept && c.Eligible && c.ColdReady && c.NoDemand && c.NoWriter
		switch h.stage {
		case "":
			s.State = "running"
			s.CanPark = allow
		case "park", "capture", "checkpoint", "retire":
			s.State = "parking"
		case "release":
			s.State = "parked"
			s.CanRequeue = allow
		case "requeue", "reserve":
			s.State = "queued"
		case "provision", "create", "restore", "bind", "use":
			s.State = "restoring"
		case "settle":
			s.State = "running"
		default:
			return errHeld
		}
		if h.stage != "" && (operationID != "" || s.State != "running") {
			op := h.active.Grant.operation()
			if operationID != "" && operationID == h.park.Grant.Original.ID && op.Action == "requeue" {
				op = h.park.Grant.operation()
				s.State = "parked"
			}
			s.Operation = &op
		}
		if !s.Matches(t.pair.principal, t.pair.sandbox, operationID) {
			return errHeld
		}
		return nil
	})
	if e != nil {
		return parking.Snapshot{}, errHeld
	}
	return s, nil
}
