package controller

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

const (
	firecrackerLeaseHeader      = "X-Paseo-Firecracker-Lease"
	firecrackerLeaseLabel       = "paseo.dev/firecracker-leased"
	firecrackerExpiryAnnotation = "paseo.dev/firecracker-expires-at"
	firecrackerLeaseDuration    = 2 * time.Hour
)

type firecrackerLeaseClient interface {
	GetFirecrackerJob(context.Context, string) (*leadership.FirecrackerJob, error)
	ListLeasedFirecrackerJobs(context.Context, string) ([]leadership.FirecrackerJob, error)
	RenewFirecrackerJob(context.Context, *leadership.FirecrackerJob, string, string, string) (*leadership.FirecrackerJob, error)
	DeleteExpiredFirecrackerJob(context.Context, *leadership.FirecrackerJob) error
}

func firecrackerExpiry(job *leadership.FirecrackerJob) (time.Time, error) {
	value := job.Metadata.Annotations[firecrackerExpiryAnnotation]
	if value == "" && job.Metadata.Labels[firecrackerLeaseLabel] == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, value)
}

func firecrackerJobResponse(job *leadership.FirecrackerJob, supported bool) map[string]any {
	body := map[string]any{"job": job.Metadata.Name, "leaseSupported": supported}
	if expiry, err := firecrackerExpiry(job); err == nil && !expiry.IsZero() {
		body["expiresAt"] = expiry
	}
	return body
}

// Renew and reap both compare the Job's UID and resourceVersion in Kubernetes.
// A concurrent renewal changes the version, even across a controller handoff.
func (api firecrackerAPI) reapExpired(ctx context.Context) error {
	jobs, err := api.client.ListLeasedFirecrackerJobs(ctx, firecrackerLeaseLabel)
	if err != nil {
		return err
	}
	var failures error
	for i := range jobs {
		if err := api.reapJob(ctx, &jobs[i], time.Now()); err != nil && !errors.Is(err, leadership.ErrConflict) {
			failures = errors.Join(failures, err)
		}
	}
	return failures
}

func (api firecrackerAPI) reapJob(ctx context.Context, listed *leadership.FirecrackerJob, now time.Time) error {
	if !strings.HasPrefix(listed.Metadata.Name, "fc-") || listed.Metadata.UID == "" ||
		listed.Metadata.Labels[firecrackerLeaseLabel] != "true" || len(listed.Metadata.Owners) != 1 {
		return nil
	}
	expiry, err := firecrackerExpiry(listed)
	if err != nil || expiry.IsZero() || now.Before(expiry) {
		return err
	}
	owner := listed.Metadata.Owners[0]
	if owner.Kind != "Pod" || owner.Name == "" || owner.UID == "" ||
		listed.Metadata.Labels[podspec.FirecrackerWorkspaceLabel] != owner.UID {
		return nil
	}
	workspace, err := api.controller.client.GetSandbox(ctx, owner.Name)
	if err != nil || workspace == nil {
		// Native owner-reference garbage collection handles a missing owner.
		return err
	}
	if workspace.Metadata.UID != owner.UID || workspace.Metadata.DeletionTimestamp != nil ||
		!api.controller.writers.owns(workspace, workspace.Metadata.Labels[principalLabel]) {
		return nil
	}
	current, err := api.client.GetFirecrackerJob(ctx, listed.Metadata.Name)
	if err != nil || current == nil {
		return err
	}
	if current.Metadata.UID != listed.Metadata.UID || current.Metadata.ResourceVersion != listed.Metadata.ResourceVersion ||
		current.Metadata.DeletionTimestamp != nil || current.Finished() {
		return nil
	}
	return api.client.DeleteExpiredFirecrackerJob(ctx, current)
}
