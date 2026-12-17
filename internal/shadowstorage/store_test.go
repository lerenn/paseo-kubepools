//go:build linux

package shadowstorage

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func unknown(t *testing.T, got Result) {
	t.Helper()
	if got != (Result{Status: "unknown"}) {
		t.Fatalf("expected unknown, got %v", got)
	}
}

func TestReceiptContract(t *testing.T) {
	raw, err := os.ReadFile("testdata/receipt-v1.json")
	must(t, err)
	want := Receipt{Version, "receipt-1", Request{ideal("stack", "idle").Subject, Fence{3, 12}, "cycle-1", "checkpoint-1", "return-1", "reservation-1"}, "writer-b"}
	var got Receipt
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	must(t, d.Decode(&got))
	if got != want {
		t.Fatal("wire drift")
	}
	for _, status := range []string{"unknown", "absent"} {
		b, err := json.Marshal(Result{Status: status})
		must(t, err)
		if string(b) != "{\"status\":\""+status+"\"}" {
			t.Fatal(string(b))
		}
	}
}

func TestPreserveAndReopen(t *testing.T) {
	for _, profile := range []string{"standard", "stack"} {
		for _, state := range []string{"idle", "gated", "paused", "stopped"} {
			t.Run(profile+"/"+state, func(t *testing.T) {
				f := fresh(t, profile, state)
				f.advance(t, "sealed")
				held(t, f.store.Retire(f.cycle, f.o.Fence))
				f.advance(t, "parked")
				for range 2 {
					if r := f.read(t); r.Receipt != nil || r.Pending != nil || r.Candidate != "" {
						t.Fatal("unsolicited return")
					}
				}
				f.advance(t, "verified")
				unknown(t, f.store.Lookup(f.q))
				f.advance(t, "bound")
				got := f.store.Lookup(f.q)
				if got.Status != "bound" || got.Receipt == nil || *got.Receipt != f.receipt ||
					f.receipt.Request != f.q || f.receipt.WriterID != "writer-b" || f.receipt.ReceiptID == "" {
					t.Fatal("lost original binding")
				}
				held(t, f.store.ReturnRequested(f.q))
				_, err := f.store.Bind(f.q)
				held(t, err)
				held(t, f.store.FenceAbsent(f.q))
				r := f.read(t)
				must(t, checkTree(filepath.Join(f.store.Root, r.Candidate), f.o))
				must(t, checkTree(f.source(), f.o))
			})
		}
	}
}

func TestFencedAbsence(t *testing.T) {
	for _, stage := range []string{"parked", "restoring", "verified"} {
		t.Run(stage, func(t *testing.T) {
			f := fresh(t, "standard", "idle")
			f.advance(t, stage)
			if stage == "parked" {
				f.offer(t)
			}
			unknown(t, f.store.Lookup(f.q))
			must(t, f.store.FenceAbsent(f.q))
			if got := f.store.Lookup(f.q); got != (Result{Status: "absent"}) {
				t.Fatal("absence not durable")
			}
			held(t, f.store.ReturnRequested(f.q))
			held(t, f.store.Verify(f.q))
			_, err := f.store.Bind(f.q)
			held(t, err)
			wrong := f.q
			wrong.ReservationID += "x"
			unknown(t, f.store.Lookup(wrong))
		})
	}
}

func TestBindingRace(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		f := fresh(t, "stack", "paused")
		f.advance(t, "verified")
		start := make(chan struct{})
		results := make(chan string, 12)
		for i := range cap(results) {
			go func() {
				s := Store{f.store.Root, f.store.Now}
				<-start
				if cancel && i%2 == 0 {
					if s.FenceAbsent(f.q) == nil {
						results <- "absent"
						return
					}
				} else if _, err := s.Bind(f.q); err == nil {
					results <- "bound"
					return
				}
				results <- ""
			}()
		}
		close(start)
		winner := ""
		for range cap(results) {
			if got := <-results; got != "" {
				if winner != "" {
					t.Fatal("two commits")
				}
				winner = got
			}
		}
		if winner == "" || f.store.Lookup(f.q).Status != winner {
			t.Fatal("ambiguous winner")
		}
	}
}

func TestUncontrolledArrival(t *testing.T) {
	for _, stage := range []string{"sealed", "retiring", "parked", "restoring", "verified", "bound"} {
		for _, kind := range []string{"barrier", "demand"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				f := fresh(t, "standard", "paused")
				f.advance(t, stage)
				before := f.read(t)
				if kind == "barrier" {
					f.o.Sealed = false
					f.o.refresh()
					held(t, f.store.Observe(f.cycle.ID, f.o))
					f.o.Sealed = true
				} else {
					must(t, f.store.Demand(f.cycle.ID))
				}
				f.o.refresh()
				s := Store{f.store.Root, f.store.Now}
				held(t, s.Observe(f.cycle.ID, f.o))
				held(t, s.Retire(f.cycle, f.o.Fence))
				held(t, s.Park(f.cycle, f.o.Fence))
				held(t, s.ReturnRequested(f.q))
				held(t, s.Verify(f.q))
				_, err := s.Bind(f.q)
				held(t, err)
				unknown(t, s.Lookup(f.q))
				r := f.read(t)
				if !r.Invalid || r.Stage != before.Stage || (before.Receipt == nil) != (r.Receipt == nil) {
					t.Fatal("lost fence or history")
				}
			})
		}
	}
}

func TestCurrentAuthority(t *testing.T) {
	for name, change := range map[string]func(*Snapshot){
		"term":        func(o *Snapshot) { o.ProviderTerm++ },
		"revision":    func(o *Snapshot) { o.SnapshotRevision++ },
		"owner":       func(o *Snapshot) { o.OwnerGeneration++ },
		"route":       func(o *Snapshot) { o.RouteGeneration++ },
		"access":      func(o *Snapshot) { o.Authorized = false },
		"expiry":      func(o *Snapshot) { o.Gateway.Until = 5 },
		"safety":      func(o *Snapshot) { o.SafetyStop = true },
		"cancel":      func(o *Snapshot) { o.Canceled = true },
		"terminal":    func(o *Snapshot) { o.Terminal = true },
		"candidate":   func(o *Snapshot) { o.Return.Candidate = "other" },
		"withdrawal":  func(o *Snapshot) { o.Return.Authorized = false },
		"action":      func(o *Snapshot) { o.Return.Action = hash("other") },
		"reservation": func(o *Snapshot) { o.Return.ReservationID = "other" },
		"holds":       func(o *Snapshot) { o.Return.HoldsCleared = false },
	} {
		for _, stage := range []string{"parked", "verified", "bound"} {
			t.Run(stage+"/"+name, func(t *testing.T) {
				f := fresh(t, "standard", "gated")
				f.advance(t, stage)
				if stage == "parked" {
					f.offer(t)
				}
				change(&f.o)
				for k := range f.o.Quiet {
					f.o.Quiet[k] = Activity{f.o.Fence, "quiet"}
				}
				// An advancing fence may be adopted only before the return request.
				_ = f.store.Observe(f.cycle.ID, f.o)
				held(t, f.store.ReturnRequested(f.q))
				_, err := f.store.Bind(f.q)
				held(t, err)
				unknown(t, f.store.Lookup(f.q))
				if stage == "bound" && *f.read(t).Receipt != f.receipt {
					t.Fatal("overwrote prior receipt")
				}
			})
		}
	}
}

func TestLeadershipChange(t *testing.T) {
	f := fresh(t, "stack", "idle")
	f.advance(t, "parked")
	old := f.o.Fence
	f.o.ProviderTerm++
	f.offer(t)
	stale := f.q
	stale.ProviderTerm = old.ProviderTerm
	held(t, f.store.ReturnRequested(stale))
	must(t, f.store.ReturnRequested(f.q))
	must(t, f.store.Verify(f.q))
	_, err := f.store.Bind(stale)
	held(t, err)
	f.advance(t, "bound")
	unknown(t, f.store.Lookup(stale))
	// A leader change after conditional restoration has begun is ambiguous.
	g := fresh(t, "stack", "idle")
	g.advance(t, "verified")
	g.o.ProviderTerm++
	g.o.refresh()
	g.o.Return.Candidate = "different"
	held(t, g.store.Observe(g.cycle.ID, g.o))
	_, err = g.store.Bind(g.q)
	held(t, err)
}

func TestSecondCycle(t *testing.T) {
	f := fresh(t, "stack", "idle")
	f.advance(t, "bound")
	old := f.receipt
	f.o.PodID = old.WriterID
	f.o.State = "paused"
	f.o.BarrierID = "new-barrier"
	f.o.Return = Reservation{}
	f.o.Detached = Detachment{}
	f.o.MappedPods = 1
	f.o.RouteGeneration++
	f.o.refresh()
	c, err := f.store.Seal(f.o, &old)
	must(t, err)
	if c.ID == old.CycleID {
		t.Fatal("reused cycle")
	}
	f.cycle = c
	f.advance(t, "parked")
	f.o.refresh()
	f.o.State = "runnable"
	f.o.Return = Reservation{"return-2", "reservation-2", "writer-c", hash("next-intent"), true, true}
	must(t, f.store.Observe(c.ID, f.o))
	q := Request{f.o.Subject, f.o.Fence, c.ID, c.CheckpointID, "return-2", "reservation-2"}
	must(t, f.store.ReturnRequested(q))
	must(t, f.store.Verify(q))
	_, err = f.store.Bind(old.Request)
	held(t, err)
	next, err := f.store.Bind(q)
	must(t, err)
	unknown(t, f.store.Lookup(old.Request))
	if next.WriterID != "writer-c" || next.ReceiptID == old.ReceiptID || f.read(t).History[0].Binding != old {
		t.Fatal("cycle reuse")
	}
}

func TestUnavailableReceipt(t *testing.T) {
	for _, fault := range []string{"lock", "missing", "partial", "checksum", "expired"} {
		t.Run(fault, func(t *testing.T) {
			f := fresh(t, "standard", "idle")
			f.advance(t, "bound")
			p := filepath.Join(f.store.Root, "journal", "state")
			switch fault {
			case "lock":
				must(t, os.Remove(filepath.Join(f.store.Root, "journal", "lock")))
			case "missing":
				must(t, os.Remove(p))
			case "partial":
				write(t, p, "{")
			case "checksum":
				raw, err := os.ReadFile(p)
				must(t, err)
				must(t, os.WriteFile(p, bytes.Replace(raw, []byte("writer-b"), []byte("writer-c"), 1), 0600))
			case "expired":
				f.store.Now = func() uint64 { return 30 }
			}
			unknown(t, f.store.Lookup(f.q))
			held(t, f.store.Initialize())
			_, err := f.store.Bind(f.q)
			held(t, err)
		})
	}
}
