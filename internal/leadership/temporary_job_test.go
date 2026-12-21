package leadership

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestPodIdentityAndConditionalJobRemoval(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/authentication.k8s.io/v1/tokenreviews":
			var x struct {
				Spec struct {
					Token     string
					Audiences []string
				}
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&x) != nil || len(x.Spec.Audiences) != 1 || x.Spec.Audiences[0] != "tasks" {
				t.Error("wrong audience")
			}
			user := "system:serviceaccount:demo:member"
			audiences := []string{"tasks"}
			uids := []string{"parent"}
			switch x.Spec.Token {
			case "namespace":
				user = "system:serviceaccount:other:member"
			case "account":
				user = "system:serviceaccount:demo:other"
			case "audience":
				audiences = []string{"other"}
			case "unbound":
				uids = nil
			case "ambiguous":
				uids = append(uids, "second")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"authenticated": true, "audiences": audiences, "user": map[string]any{"username": user, "extra": map[string]any{"authentication.kubernetes.io/pod-name": []string{"workspace"}, "authentication.kubernetes.io/pod-uid": uids}}}})
		case "/apis/batch/v1/namespaces/demo/jobs/task":
			var opts struct {
				Preconditions     struct{ UID string }
				PropagationPolicy string
			}
			if r.Method != "DELETE" || json.NewDecoder(r.Body).Decode(&opts) != nil || opts.Preconditions.UID != "original" || opts.PropagationPolicy != "Foreground" {
				t.Error("unsafe deletion")
			}
			_, _ = w.Write([]byte("{}"))
		default:
			t.Error("unexpected API")
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	c := &KubeClient{origin: server.URL, namespace: "demo", http: server.Client(), tokenFile: path}
	for _, tc := range []string{"valid", "namespace", "account", "audience", "unbound", "ambiguous"} {
		id, err := c.ReviewPodToken(context.Background(), tc, "tasks", "member")
		if err != nil || (id.Name == "workspace" && id.UID == "parent") != (tc == "valid") {
			t.Fatal(tc, err)
		}
	}
	if err := c.DeleteTemporaryJob(t.Context(), &TemporaryJob{Metadata: Metadata{Name: "task", UID: "original"}}); err != nil {
		t.Fatal(err)
	}
}
