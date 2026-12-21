package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

type stubWorkspaceClient struct {
	items     []leadership.WorkspacePod
	current   *leadership.WorkspacePod
	finalized bool
}

func (s *stubWorkspaceClient) GetWorkspace(context.Context, string) (*leadership.WorkspacePod, error) {
	return s.current, nil
}
func (s *stubWorkspaceClient) ListWorkspacePods(context.Context, string) ([]leadership.WorkspacePod, error) {
	return s.items, nil
}
func (s *stubWorkspaceClient) RemoveWorkspaceFinalizer(_ context.Context, _ *leadership.WorkspacePod, finalizer string) error {
	s.finalized = finalizer == sessionstorage.Finalizer
	return nil
}

type stubSessionSlots struct{ retired bool }

func (s *stubSessionSlots) Retire(string, string) error                    { s.retired = true; return nil }
func (*stubSessionSlots) UnboundOrphans(map[string]bool) ([]string, error) { return nil, nil }
func (*stubSessionSlots) IsCreating(string) bool                           { return false }

func TestWriterRetirementRequiresFreshStoppedPod(t *testing.T) {
	var pod leadership.WorkspacePod
	err := json.Unmarshal([]byte(`{
		"metadata":{
			"name":"sandbox", "uid":"uid-1", "deletionTimestamp":"2026-12-01T12:00:00Z",
			"labels":{"app.kubernetes.io/managed-by":"paseo-sandbox-controller","app.kubernetes.io/instance":"service","paseo.dev/principal":"user"},
			"ownerReferences":[{"kind":"Service","name":"service","uid":"service-uid"}],
			"finalizers":["paseo.dev/session-writer"]
		},
		"spec":{"nodeName":"node"},
		"status":{"containerStatuses":[{"name":"main","state":{"terminated":{"exitCode":0,"reason":"Completed","containerID":"id"}}}]}
	}`), &pod)
	if err != nil {
		t.Fatal(err)
	}
	stillRunning := pod
	stillRunning.Status.ContainerStatuses = nil
	changedIdentity := pod
	changedIdentity.Metadata.UID = "uid-2"
	for _, tc := range []struct {
		name     string
		current  *leadership.WorkspacePod
		draining bool
		want     bool
	}{
		{name: "confirmed termination", current: &pod, want: true},
		{name: "not confirmed", current: &stillRunning},
		{name: "changed Pod UID", current: &changedIdentity},
		{name: "absent", current: nil},
		{name: "cross-controller active stream", current: &pod, draining: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &stubWorkspaceClient{items: []leadership.WorkspacePod{pod}, current: tc.current}
			slots := &stubSessionSlots{}
			manager := &writerManager{
				client: client, slots: slots, locks: &workspaceLocks{}, serviceName: "service", serviceUID: "service-uid",
				draining: func(string) bool { return tc.draining },
			}
			if err := manager.retireWriters(context.Background(), func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			if slots.retired != tc.want || client.finalized != tc.want {
				t.Fatalf("retired %t and finalized %t, want %t", slots.retired, client.finalized, tc.want)
			}
		})
	}
}

func TestWriterRetirementWithHostProof(t *testing.T) {
	var pod leadership.WorkspacePod
	if err := json.Unmarshal([]byte(`{
		"metadata":{
			"name":"sandbox", "namespace":"sandbox-ns", "uid":"uid-1", "resourceVersion":"42",
			"deletionTimestamp":"2026-12-01T12:00:00Z",
			"labels":{"app.kubernetes.io/managed-by":"paseo-sandbox-controller","app.kubernetes.io/instance":"service","paseo.dev/principal":"user"},
			"ownerReferences":[{"kind":"Service","name":"service","uid":"service-uid"}],
			"finalizers":["paseo.dev/session-writer"]
		},
		"spec":{"nodeName":"node"},
		"status":{"phase":"Failed"}
	}`), &pod); err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{http.StatusNoContent, http.StatusConflict, http.StatusServiceUnavailable} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var identity writerIdentity
			if err := json.NewDecoder(r.Body).Decode(&identity); err != nil {
				t.Error(err)
			}
			if identity != (writerIdentity{Namespace: "sandbox-ns", Name: "sandbox", UID: "uid-1", Node: "node"}) ||
				r.Header.Get("Authorization") != "Bearer test-token" {
				t.Error("verifier received incorrect writer identity or authentication")
			}
			w.WriteHeader(status)
		}))
		client := &stubWorkspaceClient{items: []leadership.WorkspacePod{pod}, current: &pod}
		slots := &stubSessionSlots{}
		manager := &writerManager{
			client: client, slots: slots, locks: &workspaceLocks{}, serviceName: "service", serviceUID: "service-uid",
			fence: &writerFence{endpoint: server.URL, token: "test-token", client: *server.Client()},
		}
		err := manager.retireWriters(context.Background(), func() error { return nil })
		server.Close()
		if (err != nil) != (status == http.StatusServiceUnavailable) {
			t.Fatalf("unexpected error for host status %d: %v", status, err)
		}
		want := status == http.StatusNoContent
		if slots.retired != want || client.finalized != want {
			t.Fatalf("host status %d: retired %t and finalized %t, want %t", status, slots.retired, client.finalized, want)
		}
	}
}
