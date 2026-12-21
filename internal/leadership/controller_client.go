package leadership

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"
)

type APIError struct {
	Method              string
	Status              int
	AuthorizationDenied bool
}

func (e *APIError) Error() string {
	return fmt.Sprintf("Kubernetes API %s returned %d", e.Method, e.Status)
}

var podAuthorizationDenial = regexp.MustCompile(`: User "[^"]+" cannot (?:get|create|delete|list|patch) resource "pods" in API group "" in the namespace "[^"]+"(?:$|:)`)

func isPodAuthorizationDenial(data []byte) bool {
	var status struct {
		Kind    string
		Reason  string
		Message string
	}
	return json.Unmarshal(data, &status) == nil && status.Kind == "Status" &&
		status.Reason == "Forbidden" && podAuthorizationDenial.MatchString(status.Message)
}

type WorkspacePod struct {
	Metadata struct {
		Metadata
		Labels     map[string]string `json:"labels"`
		Finalizers []string          `json:"finalizers"`
		Namespace  string            `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		NodeName            string            `json:"nodeName"`
		Volumes             []json.RawMessage `json:"volumes"`
		EphemeralContainers []json.RawMessage
		InitContainers      []struct {
			RestartPolicy               string
			Name                        string
			VolumeMounts, VolumeDevices []json.RawMessage
		}
		Containers []struct {
			VolumeMounts, VolumeDevices []json.RawMessage
			Name                        string `json:"name"`
			Env                         []struct {
				Name string `json:"name"`
			} `json:"env"`
			Resources struct {
				Limits map[string]string `json:"limits"`
			} `json:"resources"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Reason     string `json:"reason"`
		Message    string `json:"message"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
			Reason string `json:"reason"`
		} `json:"conditions"`
		ContainerStatuses     []ContainerStatus `json:"containerStatuses"`
		InitContainerStatuses []ContainerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

type ContainerStatus struct {
	Name        string `json:"name"`
	ContainerID string `json:"containerID"`
	State       struct {
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
		Terminated *struct {
			ExitCode    int    `json:"exitCode"`
			Reason      string `json:"reason"`
			ContainerID string `json:"containerID"`
			FinishedAt  string `json:"finishedAt"`
		} `json:"terminated"`
	} `json:"state"`
}

// SessionWriterStopped requires kubelet termination evidence once a Pod was assigned to a node.
func (p WorkspacePod) SessionWriterStopped() bool {
	if p.Metadata.DeletionTimestamp == nil {
		return false
	}
	if p.Spec.NodeName == "" {
		return true
	}
	for _, container := range p.Status.ContainerStatuses {
		if container.Name == "main" {
			terminated := container.State.Terminated
			return terminated != nil && terminated.Reason != "ContainerStatusUnknown" &&
				(terminated.ContainerID != "" || container.ContainerID != "")
		}
	}
	return false
}

func (k *KubeClient) GetWorkspace(ctx context.Context, name string) (*WorkspacePod, error) {
	var pod WorkspacePod
	found, err := k.request(ctx, http.MethodGet, k.path("/api/v1", "pods", name), nil, &pod)
	if !found || err != nil {
		return nil, err
	}
	return &pod, nil
}

func (k *KubeClient) CreateWorkspace(ctx context.Context, manifest any) (*WorkspacePod, error) {
	var pod WorkspacePod
	found, err := k.request(ctx, http.MethodPost, k.path("/api/v1", "pods", ""), manifest, &pod)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kubernetes Pod collection not found")
	}
	return &pod, nil
}

func (k *KubeClient) ListWorkspacePods(ctx context.Context, selector string) ([]WorkspacePod, error) {
	return listResource[WorkspacePod](ctx, k, k.path("/api/v1", "pods", ""), selector)
}

func (k *KubeClient) ListLeases(ctx context.Context, selector string) ([]Lease, error) {
	return listResource[Lease](ctx, k, k.path("/apis/coordination.k8s.io/v1", "leases", ""), selector)
}

func listResource[T any](ctx context.Context, client *KubeClient, path, selector string) ([]T, error) {
	pageSize := 10
	query := url.Values{"labelSelector": {selector}}
	var items []T
	for {
		var page struct {
			Items    []T
			Metadata struct {
				Continue string
			}
		}
		query.Set("limit", strconv.Itoa(pageSize))
		found, err := client.request(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &page)
		if errors.Is(err, errAPIResponseTooLarge) && pageSize > 1 {
			// Keep the continuation token so the retry starts at the same position.
			pageSize /= 2
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list %s (page size %d): %w", path, pageSize, err)
		}
		if !found {
			return nil, errors.New("Kubernetes resource collection not found")
		}
		items = append(items, page.Items...)
		if page.Metadata.Continue == "" {
			return items, nil
		}
		query.Set("continue", page.Metadata.Continue)
	}
}

func (k *KubeClient) ClaimWorkspace(ctx context.Context, pod *WorkspacePod, labels, annotations map[string]string) (*WorkspacePod, error) {
	metadata := map[string]any{}
	if labels != nil {
		metadata["labels"] = labels
	}
	if annotations != nil {
		metadata["annotations"] = annotations
	}
	return k.patchWorkspace(ctx, pod, metadata)
}

func (k *KubeClient) RemoveWorkspaceFinalizer(ctx context.Context, pod *WorkspacePod, finalizer string) error {
	remaining := slices.DeleteFunc(slices.Clone(pod.Metadata.Finalizers), func(value string) bool { return value == finalizer })
	_, err := k.patchWorkspace(ctx, pod, map[string]any{"finalizers": remaining})
	return err
}

func (k *KubeClient) patchWorkspace(ctx context.Context, pod *WorkspacePod, metadata map[string]any) (*WorkspacePod, error) {
	if pod.Metadata.Name == "" || pod.Metadata.UID == "" || pod.Metadata.ResourceVersion == "" {
		return nil, errors.New("missing Kubernetes Pod identity for update")
	}
	metadata["uid"] = pod.Metadata.UID
	metadata["resourceVersion"] = pod.Metadata.ResourceVersion
	var updated WorkspacePod
	found, err := k.requestWithType(ctx, http.MethodPatch, k.path("/api/v1", "pods", pod.Metadata.Name),
		map[string]any{"metadata": metadata}, &updated, "application/merge-patch+json")
	if !found || err != nil {
		return nil, err
	}
	return &updated, nil
}

func (k *KubeClient) DeleteWorkspace(ctx context.Context, pod *WorkspacePod, compareVersion bool) error {
	meta := pod.Metadata.Metadata
	if meta.Name == "" || meta.UID == "" || (compareVersion && meta.ResourceVersion == "") {
		return errors.New("missing Kubernetes Pod identity for deletion")
	}
	if !compareVersion {
		meta.ResourceVersion = ""
	}
	return k.deleteResource(ctx, k.path("/api/v1", "pods", meta.Name), meta)
}

func (k *KubeClient) DeleteLease(ctx context.Context, lease *Lease) error {
	meta := lease.Metadata
	if meta.Name == "" || meta.UID == "" || meta.ResourceVersion == "" {
		return errors.New("missing Kubernetes Lease identity for deletion")
	}
	return k.deleteResource(ctx, k.path("/apis/coordination.k8s.io/v1", "leases", meta.Name), meta)
}

func (k *KubeClient) deleteResource(ctx context.Context, path string, meta Metadata) error {
	preconditions := map[string]string{"uid": meta.UID}
	if meta.ResourceVersion != "" {
		preconditions["resourceVersion"] = meta.ResourceVersion
	}
	input := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": preconditions}
	var result json.RawMessage
	_, err := k.request(ctx, http.MethodDelete, path, input, &result)
	return err
}

type ConfigMap struct {
	Metadata Metadata          `json:"metadata"`
	Data     map[string]string `json:"data"`
}

func (k *KubeClient) GetConfigMap(ctx context.Context, name string) (*ConfigMap, error) {
	var record ConfigMap
	found, err := k.request(ctx, http.MethodGet, k.path("/api/v1", "configmaps", name), nil, &record)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kubernetes ConfigMap not found")
	}
	return &record, nil
}

func (k *KubeClient) UpdateConfigMap(ctx context.Context, record *ConfigMap, data map[string]string) (*ConfigMap, error) {
	meta := record.Metadata
	if meta.Name == "" || meta.ResourceVersion == "" {
		return nil, errors.New("missing Kubernetes ConfigMap identity for update")
	}
	patch := map[string]any{"metadata": map[string]string{"resourceVersion": meta.ResourceVersion}, "data": data}
	var updated ConfigMap
	found, err := k.requestWithType(ctx, http.MethodPatch, k.path("/api/v1", "configmaps", meta.Name), patch, &updated, "application/merge-patch+json")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kubernetes ConfigMap not found")
	}
	return &updated, nil
}

func (k *KubeClient) Service(ctx context.Context, name string) (Metadata, error) {
	var service struct{ Metadata Metadata }
	found, err := k.request(ctx, http.MethodGet, k.path("/api/v1", "services", name), nil, &service)
	if err != nil {
		return Metadata{}, err
	}
	if !found || service.Metadata.UID == "" {
		return Metadata{}, errors.New("Kubernetes controller Service not found")
	}
	return service.Metadata, nil
}

func (k *KubeClient) CreateEvent(ctx context.Context, pod *WorkspacePod, controller, reason, message, eventType string) error {
	target := map[string]string{"apiVersion": "apps/v1", "kind": "Deployment", "name": controller, "namespace": k.namespace}
	if pod != nil {
		target = map[string]string{"apiVersion": "v1", "kind": "Pod", "name": pod.Metadata.Name, "uid": pod.Metadata.UID, "namespace": k.namespace}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	event := map[string]any{
		"apiVersion": "v1", "kind": "Event", "metadata": map[string]string{"generateName": target["name"] + "."},
		"involvedObject": target, "type": eventType, "reason": reason, "message": message,
		"firstTimestamp": now, "lastTimestamp": now, "count": 1, "source": map[string]string{"component": "paseo-pool-controller"},
	}
	var result json.RawMessage
	_, err := k.request(ctx, http.MethodPost, k.path("/api/v1", "events", ""), event, &result)
	return err
}

// VolumeClaim is the read-only identity of a named namespace-local claim.
type VolumeClaim struct {
	Metadata Metadata
	Spec     struct{ VolumeName string }
	Status   struct{ Phase string }
}

func (k *KubeClient) GetVolumeClaim(ctx context.Context, name string) (*VolumeClaim, error) {
	var claim VolumeClaim
	found, err := k.request(ctx, http.MethodGet, k.path("/api/v1", "persistentvolumeclaims", name), nil, &claim)
	if !found || err != nil {
		return nil, err
	}
	return &claim, nil
}
