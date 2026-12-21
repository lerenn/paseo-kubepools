package leadership

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

type FirecrackerJob struct {
	Metadata Metadata `json:"metadata"`
	Status   struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

func (j FirecrackerJob) Finished() bool {
	for _, condition := range j.Status.Conditions {
		if condition.Status == "True" && (condition.Type == "Complete" || condition.Type == "Failed") {
			return true
		}
	}
	return false
}

func (k *KubeClient) GetFirecrackerJob(ctx context.Context, name string) (*FirecrackerJob, error) {
	var job FirecrackerJob
	found, err := k.request(ctx, http.MethodGet, k.path("/apis/batch/v1", "jobs", name), nil, &job)
	if !found || err != nil {
		return nil, err
	}
	return &job, nil
}

func (k *KubeClient) CreateFirecrackerJob(ctx context.Context, manifest any) (*FirecrackerJob, error) {
	var job FirecrackerJob
	found, err := k.request(ctx, http.MethodPost, k.path("/apis/batch/v1", "jobs", ""), manifest, &job)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kubernetes Job collection not found")
	}
	return &job, nil
}

func (k *KubeClient) DeleteFirecrackerJob(ctx context.Context, job *FirecrackerJob) error {
	meta := job.Metadata
	if meta.Name == "" || meta.UID == "" {
		return errors.New("missing Kubernetes Job identity for deletion")
	}
	input := map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions",
		"preconditions":     map[string]string{"uid": meta.UID},
		"propagationPolicy": "Background",
	}
	var result json.RawMessage
	_, err := k.request(ctx, http.MethodDelete, k.path("/apis/batch/v1", "jobs", meta.Name), input, &result)
	return err
}
