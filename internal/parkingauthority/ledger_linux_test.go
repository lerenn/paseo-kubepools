//go:build linux

package parkingauthority

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

func require(t *testing.T, ok bool) {
	t.Helper()
	if !ok {
		t.Fatal("unexpected result")
	}
}
func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func sum(s string) string { return hash([]byte(s)) }

type fixture struct {
	t      *testing.T
	cfg    Config
	target Target
	keys   map[string]ed25519.PrivateKey
	c      control
}

func (f *fixture) key() string {
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	must(f.t, e)
	k := hex.EncodeToString(pub)
	f.keys[k] = priv
	return k
}
func (f *fixture) sign(key, domain string, message any) string {
	return hex.EncodeToString(ed25519.Sign(f.keys[key], append([]byte(domain+"\x00"), encoded(message)...)))
}
func makeFixture(t *testing.T) *fixture {
	f := &fixture{t: t, keys: map[string]ed25519.PrivateKey{}}
	dir := t.TempDir()
	must(t, os.Chmod(dir, 0700))
	path := filepath.Join(dir, "intake")
	must(t, os.WriteFile(path, nil, 0600))
	must(t, os.WriteFile(filepath.Join(dir, "binding"), []byte("original"), 0600))
	var st syscall.Stat_t
	must(t, syscall.Stat(path, &st))
	a := Assignment{FrontPrincipal: "front", Workspace: "target", Alias: "compute", Principal: "backend", Profile: "standard", Project: "project", Cycle: "first", Generation: "18446744073709551615", Binding: sum("original"), ServiceUID: "service", LedgerID: "ledger", Directory: dir, Device: strconv.FormatUint(uint64(st.Dev), 10), Inode: strconv.FormatUint(st.Ino, 10), HostKey: f.key(), AgentKey: f.key(), HumanKey: f.key(), AgentIssuer: "agent", HumanIssuer: "reviewer", HumanSubject: "person", CustodyKey: f.key()}
	f.cfg = Config{Listen: "127.0.0.1:8888", TLSDir: t.TempDir(), ControllerDNS: "caller.example.invalid", ControllerLeaf: sum("client"), Service: "cluster", Mode: "accept", Assignments: []Assignment{a}}
	f.reload()
	must(t, os.WriteFile(path, []byte(f.target.enrollment+"\n"), 0600))
	f.c = control{Enrollment: f.target.enrollment, ControllerLeaf: f.target.leaf, LeaderEpoch: "1", Guard: "18446744073709551615", Revision: sum("first"), Project: a.Project, BarrierID: "barrier", Current: true, Complete: true, Exclusive: true, Eligible: true, ColdReady: true, NoDemand: true, NoWriter: true, Explicit: true, Inventory: sum("files"), Reservation: sum("capacity"), UntilUnixMS: time.Now().Add(time.Hour).UnixMilli()}
	f.propose("park", "agent")
	return f
}
func (f *fixture) reload() {
	p, e := enroll(f.cfg)
	must(f.t, e)
	for _, t := range p.targets {
		f.target = t
	}
}
func (f *fixture) propose(action, kind string) {
	a, c := f.target.a, &f.c
	p := Projection{Challenge: "11111111-2222-4333-8444-555555555555", Decision: sum(action), Action: action, ID: "op-" + action, ExpectedRevision: c.Revision, Guard: c.Guard, CycleID: a.Cycle, ProjectID: a.Project, TargetWorkspace: a.Workspace, BindingSHA256: a.Binding, AssignmentGeneration: a.Generation, BarrierID: c.BarrierID, IssuerID: a.AgentIssuer, SubjectKind: kind, SubjectID: "unrelated", SourceWorkspace: "other", ExpiresUnixMS: time.Now().Add(time.Hour).UnixMilli()}
	c.SourceProject = a.Project
	if kind == "human" {
		p.IssuerID = a.HumanIssuer
		p.SubjectID = a.HumanSubject
		p.SourceWorkspace = ""
		c.SourceProject = ""
	}
	c.AuthenticatedSubject = p.SubjectID
	c.AttachedWorkspace = p.SourceWorkspace
	c.ActorKind = kind
	c.Stage = action
	c.Approval = approval{Grant: Grant{p, "grant-" + action, sum(action + "-occurrence"), sum(action + "-head"), "holder", "1"}}
	f.refresh(action)
}
func (f *fixture) refresh(stage string) {
	must(f.t, f.target.within(f.t.Context(), false, func(x *section) error {
		f.c.Head = x.head
		f.c.PreviousReceipt = x.history.receipt
		f.c.Stage = stage
		return nil
	}))
	f.publish()
}
func (f *fixture) publish() {
	a := f.target.a
	c := &f.c
	k := a.AgentKey
	if c.ActorKind == "human" {
		k = a.HumanKey
	}
	if c.Approval != (approval{}) {
		c.Approval.Signature = f.sign(k, "parking.approval.v1", c.Approval.Grant)
	}
	w := witness{*c, f.sign(a.HostKey, "parking.host.v1", *c), f.sign(a.CustodyKey, "parking.custody.v1", *c)}
	must(f.t, os.WriteFile(filepath.Join(a.Directory, "current"), encoded(w), 0600))
}
func (f *fixture) accept() parking.Operation {
	op := f.c.Approval.Grant.operation()
	must(f.t, f.target.Apply(f.t.Context(), op))
	f.c.Revision = sum("accepted-" + op.Action)
	f.refresh("status")
	return op
}
func (f *fixture) effect(stage string) {
	f.refresh(stage)
	ctx := f.t.Context()
	must(f.t, f.target.WithEffect(ctx, stage, func(p Permit) (string, error) {
		require(f.t, !p.Live())
		if e := p.Check(); e != nil {
			return "", e
		}
		require(f.t, p.Live())
		return sum(stage), nil
	}))
	f.c.Revision = sum("after-" + stage)
	f.refresh("status")
}

func TestCycle(t *testing.T) {
	for _, actor := range []string{"agent", "human"} {
		t.Run(actor, func(t *testing.T) {
			f := makeFixture(t)
			ctx := t.Context()
			f.propose("park", actor)
			s, e := f.target.Lookup(ctx, "")
			must(t, e)
			require(t, s.CanPark)
			park := f.accept()
			f.reload()
			require(t, f.target.Apply(ctx, park) != nil)
			s, e = f.target.Lookup(ctx, park.ID)
			must(t, e)
			require(t, *s.Operation == park && s.State == "parking" && !s.CanPark && !s.CanRequeue)
			for _, stage := range []string{"capture", "checkpoint", "retire", "release"} {
				f.effect(stage)
			}
			s, e = f.target.Lookup(ctx, "")
			must(t, e)
			require(t, s.CanRequeue)
			f.propose("requeue", actor)
			back := f.accept()
			for _, stage := range []string{"reserve", "provision", "create", "restore", "bind", "use", "settle"} {
				f.effect(stage)
			}
			f.reload()
			for _, op := range []parking.Operation{park, back} {
				s, e = f.target.Lookup(ctx, op.ID)
				must(t, e)
				require(t, *s.Operation == op && !s.CanPark && !s.CanRequeue && f.target.Apply(ctx, op) != nil)
			}
			s, e = f.target.Lookup(ctx, "")
			must(t, e)
			require(t, s.State == "running" && s.Operation == nil && !s.CanPark)
			_, e = f.target.Lookup(ctx, "unknown")
			require(t, e != nil)
		})
	}
}
func TestDecision(t *testing.T) {
	for _, change := range []string{"wrong-project", "source", "expired", "human", "guard", "demand", "leader", "mapping", "generation", "digest", "actor", "issuer", "cycle", "precision", "holder", "custody", "assignment", "explicit", "writer", "inventory", "reservation", "decision", "controller", "missing-source", "changed-revision"} {
		t.Run(change, func(t *testing.T) {
			f := makeFixture(t)
			c := &f.c
			g := &c.Approval.Grant
			p := &g.Original
			op := g.operation()
			switch change {
			case "wrong-project":
				c.SourceProject = "other"
			case "source":
				c.AttachedWorkspace = "other-source"
			case "expired":
				p.ExpiresUnixMS = time.Now().UnixMilli()
			case "human":
				p.SubjectKind = "human"
			case "guard":
				p.Guard = "01"
				c.Guard = "01"
			case "demand":
				c.NoDemand = false
			case "leader":
				c.LeaderEpoch = "2"
			case "mapping":
				c.Enrollment = sum("wrong")
			case "generation":
				p.AssignmentGeneration = "new"
			case "digest":
				p.BindingSHA256 = sum("changed")
			case "actor":
				c.AuthenticatedSubject = "another"
			case "issuer":
				p.IssuerID = "other"
			case "cycle":
				p.CycleID = "new"
			case "precision":
				p.ExpiresUnixMS = 9007199254740992
			case "holder":
				g.Holder = ""
			case "custody":
				c.ColdReady = false
			case "assignment":
				p.TargetWorkspace = "other"
			case "explicit":
				c.Explicit = false
			case "writer":
				c.NoWriter = false
			case "inventory":
				c.Inventory = ""
			case "reservation":
				c.Reservation = ""
			case "decision":
				p.Decision = strings.Repeat("0", 64)
			case "controller":
				c.ControllerLeaf = sum("new")
			case "missing-source":
				p.SourceWorkspace = ""
				c.AttachedWorkspace = ""
			case "changed-revision":
				c.Revision = sum("advanced")
			}
			f.publish()
			require(t, f.target.Apply(t.Context(), op) != nil)
			data, e := os.ReadFile(filepath.Join(f.target.a.Directory, "intake"))
			must(t, e)
			require(t, len(data) == 65)
		})
	}
}
func TestLoss(t *testing.T) {
	for _, fault := range []string{"drift", "expiry", "deadline", "revoked", "lost", "nested", "no-check", "changed-grant"} {
		t.Run(fault, func(t *testing.T) {
			f := makeFixture(t)
			ctx := t.Context()
			if fault == "expiry" {
				f.c.Approval.Grant.Original.ExpiresUnixMS = time.Now().Add(250 * time.Millisecond).UnixMilli()
				f.publish()
			}
			op := f.accept()
			f.refresh("capture")
			if fault == "deadline" {
				f.c.UntilUnixMS = time.Now().Add(250 * time.Millisecond).UnixMilli()
				f.publish()
			}
			if fault == "changed-grant" {
				f.c.Approval.Grant.Original.ExpiresUnixMS++
				f.publish()
			}
			calls, effects := 0, 0
			var retained Permit
			run := func(p Permit) (string, error) {
				calls++
				retained = p
				if fault == "no-check" {
					return sum("invalid"), nil
				}
				if e := p.Check(); e != nil {
					return "", e
				}
				switch fault {
				case "drift":
					f.c.Guard = "4"
					f.publish()
				case "expiry":
					time.Sleep(time.Until(time.UnixMilli(p.Grant.Original.ExpiresUnixMS)))
				case "deadline":
					deadline := f.c.UntilUnixMS
					f.c.UntilUnixMS += 10000
					f.publish()
					must(t, p.Check())
					time.Sleep(time.Until(time.UnixMilli(deadline)))
				case "revoked":
					f.c.Eligible = false
					f.publish()
				case "nested":
					require(t, f.target.Apply(ctx, op) != nil)
					return "", errHeld
				}
				if e := p.Check(); e != nil || !p.Live() {
					return "", errHeld
				}
				effects++
				return "", errHeld
			}
			require(t, f.target.WithEffect(ctx, "capture", run) != nil)
			if retained.Live != nil {
				require(t, !retained.Live() && retained.Check() != nil)
			}
			f.reload()
			require(t, f.target.WithEffect(ctx, "capture", run) != nil)
			require(t, calls <= 1 && (fault == "lost" && effects == 1 || fault != "lost" && effects == 0))
		})
	}
}
func TestContinuity(t *testing.T) {
	for _, fault := range []string{"replace", "partial", "new-cycle", "new-binding", "read-only", "forged", "ambiguous", "takeover"} {
		t.Run(fault, func(t *testing.T) {
			f := makeFixture(t)
			op := f.accept()
			path := filepath.Join(f.target.a.Directory, "intake")
			switch fault {
			case "replace":
				b, e := os.ReadFile(path)
				must(t, e)
				must(t, os.Rename(path, path+".old"))
				must(t, os.WriteFile(path, b, 0600))
			case "partial":
				w, e := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				must(t, e)
				_, e = w.WriteString("partial")
				must(t, e)
				must(t, w.Close())
			case "new-cycle":
				f.cfg.Assignments[0].Cycle = "second"
			case "new-binding":
				f.cfg.Assignments[0].Binding = sum("different")
			case "read-only":
				f.cfg.Mode = "read-only"
			case "forged":
				f.c.Guard = "2"
				must(t, os.WriteFile(filepath.Join(f.target.a.Directory, "current"), encoded(witness{Control: f.c}), 0600))
			case "ambiguous":
				f.cfg.Assignments = append(f.cfg.Assignments, f.target.a)
				_, e := enroll(f.cfg)
				require(t, e != nil)
				return
			case "takeover":
				f.c.LeaderEpoch = "2"
				f.refresh("capture")
			}
			f.reload()
			_, e := f.target.Lookup(t.Context(), op.ID)
			require(t, (e == nil) == (fault == "takeover" || fault == "read-only"))
			require(t, f.target.Apply(t.Context(), op) != nil && f.target.WithEffect(t.Context(), "capture", func(Permit) (string, error) { t.Fatal("called"); return "", nil }) != nil)
		})
	}
}

func TestBindingAndExclusion(t *testing.T) {
	f := makeFixture(t)
	p, e := enroll(f.cfg)
	target := p.targets[f.target.pair]
	must(t, e)
	_, ok := p.targets[pair{"other", f.target.pair.sandbox}]
	require(t, !ok)
	op := f.c.Approval.Grant.operation()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- target.Apply(t.Context(), op) }()
	}
	a, b := <-results, <-results
	require(t, (a == nil) != (b == nil))
	f.c.Revision = sum("ack")
	f.refresh("capture")
	must(t, os.WriteFile(filepath.Join(target.a.Directory, "binding"), []byte("edited"), 0600))
	_, e = target.Lookup(t.Context(), op.ID)
	require(t, e != nil)
	require(t, target.WithEffect(t.Context(), "capture", func(Permit) (string, error) { t.Fatal("changed binding"); return "", nil }) != nil)
}
