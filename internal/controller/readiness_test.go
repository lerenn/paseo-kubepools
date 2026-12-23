package controller

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/parking"
)

func TestRequeueReadinessBelongsToWriter(t *testing.T) {
	for _, source := range []string{"never-ready", "ready-at-restore", "ready-before-stop", "passive-only"} {
		t.Run(source, func(t *testing.T) {
			f := newManual(t, parkingPool)
			f.launch(t)
			f.park(t)
			f.api.pending = source != "ready-at-restore"
			if f.apply(t, "requeue", "first", f.status(t, "")).State != "restoring" {
				t.Fatal("missing acceptance")
			}
			original := f.api.pod
			f.restart(t)
			q := parking.Request{WorkspaceID: f.call.Workspace, OperationID: "first"}
			check := func(want string) {
				t.Helper()
				before, n := f.journal(t)
				got := f.h.parkingResult(t.Context(), "worker", "tools", "status", q, false)
				if got.State != want || got.OperationID != "first" || got.CanPark || got.CanRequeue ||
					want == "unknown" && got != q.Unknown() {
					t.Fatalf("want %s, got %+v", want, got)
				}
				if after, m := f.journal(t); n != m || !bytes.Equal(before, after) {
					t.Fatal("passive read appended readiness")
				}
			}
			if f.api.pending {
				check("restoring")
			}
			if source != "never-ready" {
				original.Status.Phase = "Running"
				original.Status.Conditions[0].Status = "True"
				check("running")
			}
			switch source {
			case "ready-before-stop", "ready-at-restore":
				if _, err := f.c.Stop(t.Context(), f.call); err != nil {
					t.Fatal(err)
				}
			default:
				original.Status.Phase = "Failed"
				original.Status.Conditions[0].Status = "False"
				if _, err := f.c.Status(t.Context(), f.call); err != nil {
					t.Fatal(err)
				}
			}
			stoppedContainers(t, original)
			if err := f.c.writers.retireCandidate(t.Context(), original); err != nil || f.api.pod != nil {
				t.Fatal("ordinary retirement", err)
			}
			f.api.pending = true
			f.restart(t)
			f.launch(t)
			if f.api.pod.Metadata.UID == original.Metadata.UID {
				t.Fatal("writer unchanged")
			}
			f.restart(t)
			data, _ := f.journal(t)
			want := "unknown"
			if source == "ready-before-stop" || source == "ready-at-restore" {
				want = "running"
				if !bytes.Contains(data, wireJSON([]readyReceipt{{"first", original.Metadata.UID}})) {
					t.Fatal("missing prior writer receipt")
				}
			} else if bytes.Contains(data, []byte(`"Ready"`)) {
				t.Fatal("unobserved readiness serialized")
			}
			check(want)
			f.api.pod.Status.Phase = "Running"
			f.api.pod.Status.Conditions[0].Status = "True"
			f.launch(t)
			check(want)
			if f.apply(t, "park", "second-pause", f.status(t, "")).State != "parking" {
				t.Fatal("new writer could not park")
			}
			f.retire(t, f.api.pod)
			f.restart(t)
			check(want)
			f.api.pending = false
			if f.apply(t, "requeue", "second", f.status(t, "")).State != "restoring" {
				t.Fatal("next return")
			}
			f.restart(t)
			check(want)
			if f.status(t, "second").State != "running" || f.status(t, "pause").State != "parked" {
				t.Fatal("other receipts lost")
			}
		})
	}
}

func TestReadyReceiptValidation(t *testing.T) {
	f := newManual(t, parkingPool)
	f.launch(t)
	f.park(t)
	if f.apply(t, "requeue", "first", f.status(t, "")).State != "restoring" {
		t.Fatal("return")
	}
	data, n := f.journal(t)
	valid := string(wireJSON([]readyReceipt{{"first", f.api.pod.Metadata.UID}}))
	if !bytes.Contains(data, []byte(valid)) {
		t.Fatal("missing positive receipt")
	}
	for _, replacement := range []string{`null`, `[]`, `[{}]`, `[{"OperationID":"first","PodUID":""}]`,
		strings.Replace(valid, "PodUID", "podUID", 1), strings.Replace(valid, "PodUID", `other":1,"PodUID`, 1),
		strings.Replace(valid, "PodUID", `PodUID":"other","PodUID`, 1), valid + `,"Ready":` + valid} {
		raw := bytes.Replace(data, []byte(valid), []byte(replacement), 1)
		if err := f.c.store.AppendParking(f.name, n, raw); err != nil {
			t.Fatal(err)
		}
		n++
		if _, _, err := f.c.parkingRecord(f.name); err == nil {
			t.Fatal("invalid receipt accepted", replacement)
		}
	}
	legacy := bytes.Replace(data, []byte(`,"Ready":`+valid), nil, 1)
	if err := f.c.store.AppendParking(f.name, n, legacy); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	if f.status(t, "first").State != "running" || !f.status(t, "").CanPark {
		t.Fatal("legacy current writer evidence rejected")
	}
	if after, m := f.journal(t); m != n+1 || !bytes.Equal(after, legacy) {
		t.Fatal("old journal rewritten by lookup")
	}
}
