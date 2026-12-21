package leadership

import (
	"context"
	"fmt"
	"net/http"
	"slices"
)

const FirecrackerAudience = "paseo-firecracker"

type PodIdentity struct {
	Name string
	UID  string
}

// ReviewFirecrackerToken accepts only a pod-bound token for the workspace
// service account in this controller's namespace and the dedicated audience.
func (k *KubeClient) ReviewFirecrackerToken(ctx context.Context, token string) (PodIdentity, error) {
	input := map[string]any{
		"apiVersion": "authentication.k8s.io/v1",
		"kind":       "TokenReview",
		"spec": map[string]any{
			"token": token, "audiences": []string{FirecrackerAudience},
		},
	}
	var reply struct {
		Status struct {
			Authenticated bool
			Audiences     []string
			User          struct {
				Username string
				Extra    map[string][]string
			}
		}
	}
	found, err := k.request(ctx, http.MethodPost, "/apis/authentication.k8s.io/v1/tokenreviews", input, &reply)
	if err != nil {
		return PodIdentity{}, err
	}
	status := reply.Status
	if !found || !status.Authenticated || !slices.Contains(status.Audiences, FirecrackerAudience) ||
		status.User.Username != fmt.Sprintf("system:serviceaccount:%s:default", k.namespace) {
		return PodIdentity{}, nil
	}
	names := status.User.Extra["authentication.kubernetes.io/pod-name"]
	uids := status.User.Extra["authentication.kubernetes.io/pod-uid"]
	if len(names) != 1 || len(uids) != 1 || names[0] == "" || uids[0] == "" {
		return PodIdentity{}, nil
	}
	return PodIdentity{Name: names[0], UID: uids[0]}, nil
}
