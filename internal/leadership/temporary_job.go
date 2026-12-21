package leadership

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

type TemporaryJob struct {
	Metadata Metadata `json:"metadata"`
	Status   struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

func (j TemporaryJob) Finished() bool {
	for _, condition := range j.Status.Conditions {
		if condition.Status == "True" && (condition.Type == "Complete" || condition.Type == "Failed") {
			return true
		}
	}
	return false
}

func (k *KubeClient) GetTemporaryJob(ctx context.Context, name string) (*TemporaryJob, error) {
	var job TemporaryJob
	found, err := k.request(ctx, http.MethodGet, k.path("/apis/batch/v1", "jobs", name), nil, &job)
	if !found || err != nil {
		return nil, err
	}
	return &job, nil
}

func (k *KubeClient) CreateTemporaryJob(ctx context.Context, manifest any) (*TemporaryJob, error) {
	var job TemporaryJob
	found, err := k.request(ctx, http.MethodPost, k.path("/apis/batch/v1", "jobs", ""), manifest, &job)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kubernetes Job collection not found")
	}
	return &job, nil
}

func (k *KubeClient) DeleteTemporaryJob(ctx context.Context, job *TemporaryJob) error {
	meta := job.Metadata
	if meta.Name == "" || meta.UID == "" {
		return errors.New("missing Kubernetes Job identity for deletion")
	}
	input := map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions",
		"preconditions":     map[string]string{"uid": meta.UID},
		"propagationPolicy": "Foreground",
	}
	var result json.RawMessage
	_, err := k.request(ctx, http.MethodDelete, k.path("/apis/batch/v1", "jobs", meta.Name), input, &result)
	return err
}
