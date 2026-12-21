package leadership

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClaimWorkspacePreservesAnnotations(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/namespaces/test/pods/warm" ||
			r.Header.Get("Content-Type") != "application/merge-patch+json" || r.Header.Get("Authorization") != "Bearer projected-token" {
			t.Errorf("incorrect claim request %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		var patch struct{ Metadata map[string]json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			t.Error(err)
		}
		if _, present := patch.Metadata["annotations"]; present {
			t.Error("claim must not delete existing annotations with a null patch")
		}
		for key, want := range map[string]string{"uid": `"uid-1"`, "resourceVersion": `"rv-1"`, "labels": `{"paseo.dev/assignment":"workspace"}`} {
			if string(patch.Metadata[key]) != want {
				t.Errorf("%s patch = %s, want %s", key, patch.Metadata[key], want)
			}
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"warm","uid":"uid-1","annotations":{"paseo.dev/git-layout":"linked"}}}`))
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("projected-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &KubeClient{origin: server.URL, namespace: "test", tokenFile: tokenPath, http: server.Client()}
	pod := &WorkspacePod{}
	pod.Metadata.Metadata = Metadata{Name: "warm", UID: "uid-1", ResourceVersion: "rv-1"}
	got, err := client.ClaimWorkspace(context.Background(), pod, map[string]string{"paseo.dev/assignment": "workspace"}, nil)
	if err != nil || got.Metadata.Annotations["paseo.dev/git-layout"] != "linked" {
		t.Fatalf("claim = %+v, %v", got, err)
	}
}

func TestListWorkspacePodsRetriesOversizedContinuationPage(t *testing.T) {
	oversized := []byte(`{"items":[{"metadata":{"annotations":{"large":"` +
		strings.Repeat("x", maxAPIResponseBytes) + `"}}}]}`)
	type request struct{ limit, cursor string }
	requests := make(chan request, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		got := request{query.Get("limit"), query.Get("continue")}
		requests <- got
		if query.Get("labelSelector") != "profile=standard" {
			t.Errorf("selector changed: %s", r.URL.RawQuery)
		}
		switch got {
		case request{"10", ""}:
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"first"}}],"metadata":{"continue":"second+token"}}`))
		case request{"10", "second+token"}:
			_, _ = w.Write(oversized)
		case request{"5", "second+token"}:
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"second"}}],"metadata":{"continue":"third"}}`))
		case request{"5", "third"}:
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"third"}}]}`))
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("projected-token"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &KubeClient{origin: server.URL, namespace: "test", tokenFile: tokenPath, http: server.Client()}
	pods, err := client.ListWorkspacePods(context.Background(), "profile=standard")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, pod := range pods {
		names = append(names, pod.Metadata.Name)
	}
	if !slices.Equal(names, []string{"first", "second", "third"}) || len(requests) != 4 {
		t.Fatalf("pods = %v, request count = %d", names, len(requests))
	}
}
