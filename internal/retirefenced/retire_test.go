package retirefenced

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

type fakeKube struct {
	initial, fresh *leadership.WorkspacePod
	gets           int
	released       string
}

func (f *fakeKube) ServiceUID(context.Context, string) (string, error) { return "service-uid", nil }
func (f *fakeKube) GetWorkspace(context.Context, string) (*leadership.WorkspacePod, error) {
	f.gets++
	if f.gets == 1 {
		return f.initial, nil
	}
	return f.fresh, nil
}
func (f *fakeKube) RemoveWorkspaceFinalizer(_ context.Context, pod *leadership.WorkspacePod, finalizer string) error {
	f.released = pod.Metadata.ResourceVersion + "/" + finalizer
	return nil
}

type fakeStore struct{ bound, retired string }

func (f *fakeStore) BoundPod(string) (string, error) { return f.bound, nil }
func (f *fakeStore) Retire(pod, workspace string) error {
	f.retired = pod + "/" + workspace
	return nil
}

func TestRetireRequiresProofAndFreshPreconditions(t *testing.T) {
	now := time.Now()
	terminating := now.Add(-12 * time.Minute)
	pod := &leadership.WorkspacePod{}
	pod.Metadata.Name = "workspace-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pod.Metadata.UID = "uid"
	pod.Metadata.ResourceVersion = "1"
	pod.Metadata.DeletionTimestamp = &terminating
	pod.Metadata.Labels = map[string]string{
		"app.kubernetes.io/managed-by": "paseo-pool-controller",
		"app.kubernetes.io/instance":   "backend",
		"paseo.dev/assignment":         "workspace-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	pod.Metadata.Finalizers = []string{sessionstorage.Finalizer}
	pod.Metadata.Owners = []leadership.Owner{{UID: "service-uid"}}
	pod.Spec.NodeName = "node"
	fresh := *pod
	fresh.Metadata.ResourceVersion = "2"
	for _, tc := range []struct {
		name, bound, uid                                                      string
		dryRun, confirmed, freshMismatch, wantError, wantStorage, wantRelease bool
	}{
		{name: "dry run", uid: "uid", dryRun: true},
		{name: "confirmation required", uid: "uid", wantError: true},
		{name: "exact UID required", uid: "different", confirmed: true, wantError: true},
		{name: "writer belongs to another Pod", uid: "uid", bound: "different", confirmed: true, wantError: true},
		{name: "fresh UID mismatch", uid: "uid", confirmed: true, freshMismatch: true, wantError: true, wantStorage: true},
		{name: "fresh resource version", uid: "uid", confirmed: true, wantStorage: true, wantRelease: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := fresh
			if tc.freshMismatch {
				target.Metadata.UID = "new-uid"
			}
			kube := &fakeKube{initial: pod, fresh: &target}
			store := &fakeStore{bound: tc.bound}
			var buf bytes.Buffer
			err := Run(context.Background(), kube, store, Options{Service: "backend", Pod: pod.Metadata.Name, UID: tc.uid,
				Now: now, Output: &buf, DryRun: tc.dryRun, Confirmed: tc.confirmed})
			if (err != nil) != tc.wantError {
				t.Fatalf("error %v", err)
			}
			if (store.retired != "") != tc.wantStorage || (kube.released != "") != tc.wantRelease {
				t.Fatalf("unexpected writes: storage=%s finalizer=%s", store.retired, kube.released)
			}
			if tc.wantRelease && kube.released != "2/"+sessionstorage.Finalizer {
				t.Fatalf("finalizer request ignored fresh version: %s", kube.released)
			}
			if tc.dryRun && !strings.Contains(buf.String(), `"step":"dry-run"`) {
				t.Fatalf("missing dry-run report: %s", buf.String())
			}
		})
	}
}
