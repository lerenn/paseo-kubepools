package leadership

import (
	"context"
	"encoding/json"
	"net/http"
)

type DockerStateClaim struct {
	APIVersion string   `json:"apiVersion,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Metadata   Metadata `json:"metadata"`
	Status     struct {
		Phase string `json:"phase,omitempty"`
	} `json:"status,omitzero"`
	Spec struct {
		VolumeName   string   `json:"volumeName,omitempty"`
		StorageClass string   `json:"storageClassName"`
		VolumeMode   string   `json:"volumeMode"`
		AccessModes  []string `json:"accessModes"`
		Resources    struct {
			Requests map[string]string `json:"requests"`
		} `json:"resources"`
	} `json:"spec"`
}

func (k *KubeClient) ListDockerStateClaims(ctx context.Context) ([]DockerStateClaim, error) {
	return listResource[DockerStateClaim](ctx, k, k.path("/api/v1", "persistentvolumeclaims", ""), "")
}

func (k *KubeClient) GetDockerStateClaim(ctx context.Context, name string) (*DockerStateClaim, error) {
	var claim DockerStateClaim
	found, err := k.request(ctx, http.MethodGet, k.path("/api/v1", "persistentvolumeclaims", name), nil, &claim)
	if !found || err != nil {
		return nil, err
	}
	return &claim, nil
}

func (k *KubeClient) CreateDockerStateClaim(ctx context.Context, claim *DockerStateClaim) error {
	claim.APIVersion, claim.Kind = "v1", "PersistentVolumeClaim"
	var result json.RawMessage
	_, err := k.request(ctx, http.MethodPost, k.path("/api/v1", "persistentvolumeclaims", ""), claim, &result)
	return err
}

func (k *KubeClient) MarkDockerStateClaim(ctx context.Context, claim *DockerStateClaim, annotation string) error {
	var result json.RawMessage
	_, err := k.requestWithType(ctx, http.MethodPatch, k.path("/api/v1", "persistentvolumeclaims", claim.Metadata.Name), map[string]any{
		"metadata": map[string]any{
			"uid": claim.Metadata.UID, "resourceVersion": claim.Metadata.ResourceVersion,
			"annotations": map[string]string{annotation: "true"},
		},
	}, &result, "application/merge-patch+json")
	return err
}

func (k *KubeClient) DeleteDockerStateClaim(ctx context.Context, claim *DockerStateClaim) error {
	return k.deleteResource(ctx, k.path("/api/v1", "persistentvolumeclaims", claim.Metadata.Name), claim.Metadata)
}
