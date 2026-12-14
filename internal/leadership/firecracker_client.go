package leadership

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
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
	return k.deleteFirecrackerJob(ctx, job, "")
}

func (k *KubeClient) deleteFirecrackerJob(ctx context.Context, job *FirecrackerJob, resourceVersion string) error {
	meta := job.Metadata
	if meta.Name == "" || meta.UID == "" {
		return errors.New("missing Kubernetes Job identity for deletion")
	}
	preconditions := map[string]string{"uid": meta.UID}
	if resourceVersion != "" {
		preconditions["resourceVersion"] = resourceVersion
	}
	input := map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions",
		"preconditions":     preconditions,
		"propagationPolicy": "Background",
	}
	var result json.RawMessage
	_, err := k.request(ctx, http.MethodDelete, k.path("/apis/batch/v1", "jobs", meta.Name), input, &result)
	return err
}

func (k *KubeClient) ListLeasedFirecrackerJobs(ctx context.Context, label string) ([]FirecrackerJob, error) {
	var jobs []FirecrackerJob
	next := ""
	for {
		query := url.Values{"labelSelector": {label + "=true"}, "limit": {"100"}}
		if next != "" {
			query.Set("continue", next)
		}
		var page struct {
			Items    []FirecrackerJob `json:"items"`
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
		}
		_, err := k.request(ctx, http.MethodGet, k.path("/apis/batch/v1", "jobs", "")+"?"+query.Encode(), nil, &page)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, page.Items...)
		next = page.Metadata.Continue
		if next == "" {
			return jobs, nil
		}
	}
}

func (k *KubeClient) RenewFirecrackerJob(ctx context.Context, job *FirecrackerJob, label, annotation, expiry string) (*FirecrackerJob, error) {
	meta := job.Metadata
	if meta.UID == "" || meta.ResourceVersion == "" {
		return nil, errors.New("missing Kubernetes Job identity for renewal")
	}
	patch := map[string]any{"metadata": map[string]any{
		"uid": meta.UID, "resourceVersion": meta.ResourceVersion,
		"labels": map[string]string{label: "true"}, "annotations": map[string]string{annotation: expiry},
	}}
	var renewed FirecrackerJob
	found, err := k.requestWithType(ctx, http.MethodPatch, k.path("/apis/batch/v1", "jobs", meta.Name), patch, &renewed, "application/merge-patch+json")
	if err != nil || !found {
		return nil, err
	}
	return &renewed, nil
}

func (k *KubeClient) DeleteExpiredFirecrackerJob(ctx context.Context, job *FirecrackerJob) error {
	if job.Metadata.UID == "" || job.Metadata.ResourceVersion == "" {
		return errors.New("missing Kubernetes Job identity for expiry")
	}
	return k.deleteFirecrackerJob(ctx, job, job.Metadata.ResourceVersion)
}
