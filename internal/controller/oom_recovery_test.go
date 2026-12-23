package controller

import (
	"bytes"
	"errors"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func markMainOOM(t *testing.T, p *leadership.WorkspacePod) {
	t.Helper()
	p.Status.ContainerStatuses = nil
	stoppedContainers(t, p)
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == "main" {
			c.State.Terminated.Reason = "OOMKilled"
			c.State.Terminated.ExitCode = 137
			return
		}
	}
	t.Fatal("missing main container")
}

func TestOOMRecoveryDuringRetirement(t *testing.T) {
	ctx := t.Context()
	f, a := relaunchFixture(t, parkingPool)
	f.launch(t)
	f.restart(t)
	f.launch(t)
	p := a.pod
	inode, err := f.c.store.SessionInode(f.name, p.Metadata.Name)
	if err != nil {
		t.Fatal(err)
	}
	markMainOOM(t, p)
	first, err := f.c.Launch(ctx, f.call)
	if err != nil || p.Metadata.DeletionTimestamp == nil {
		t.Fatalf("OOM: %v %v", first, err)
	}
	failure := first.(map[string]any)["start"].(map[string]any)["replaced"].(*Failure)
	if failure.Reason != "OOMKilled" || failure.Container != "main" {
		t.Fatal(failure)
	}

	// A missing finalizer alone cannot prove storage retirement.
	finalizers := p.Metadata.Finalizers
	p.Metadata.Finalizers = nil
	_, err = f.c.Launch(ctx, f.call)
	expectCompatibilityHold(t, err)
	p.Metadata.Finalizers = finalizers
	f.launch(t)
	if err := f.c.writers.retireCandidate(ctx, p); err != nil || a.pod != nil {
		t.Fatal("retire", err)
	}

	// Kubernetes can keep returning the old object during its deletion grace
	// period even after the API acknowledged finalizer removal.
	p.Metadata.Finalizers = nil
	a.pod = p
	before, n := f.journal(t)
	for range 2 {
		reply, err := f.c.Launch(ctx, f.call)
		if err != nil {
			t.Fatal(err)
		}
		body := reply.(map[string]any)
		if !body["sandbox"].(*instanceStatus).Deleting || body["start"] != nil {
			t.Fatal(body)
		}
	}
	if f.c.compatibleRunning(f.call.Principal, f.name, p) || f.c.checkRunning(f.call.Principal, f.name, p, recoverLaunch) {
		t.Fatal("retired pod accepted as a writer or provisioning candidate")
	}
	uid := p.Metadata.UID
	p.Metadata.UID = "another-writer"
	_, err = f.c.Launch(ctx, f.call)
	expectCompatibilityHold(t, err)
	p.Metadata.UID = uid
	after, m := f.journal(t)
	if n != m || !bytes.Equal(before, after) || a.creates != 1 || a.deletes != 1 {
		t.Fatal("poll changed journal or pod")
	}
	if current, err := f.c.store.SessionInode(f.name, ""); err != nil || current != inode {
		t.Fatal("session rebound while deleting", err)
	}

	a.pod = nil
	reply, err := f.c.Launch(ctx, f.call)
	if err != nil || a.pod == nil || a.pod.Metadata.UID == uid || a.creates != 2 {
		t.Fatal("replacement", err)
	}
	if start, ok := reply.(map[string]any)["start"].(map[string]any); ok && start["replaced"] != nil {
		t.Fatal("duplicate OOM report")
	}
	if current, err := f.c.store.SessionInode(f.name, a.pod.Metadata.Name); err != nil || current != inode {
		t.Fatal("session not preserved", err)
	}
	replacement := a.pod
	markMainOOM(t, replacement)
	_, err = f.c.Launch(ctx, f.call)
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != 409 || refusal.Message != f.c.crashes.loopMessage(f.name, replacement.Metadata.UID) || a.deletes != 1 || a.pod != replacement {
		t.Fatalf("crash loop not held: %v", err)
	}
}
