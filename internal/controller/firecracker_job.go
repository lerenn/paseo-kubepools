package controller

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/execstream"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

type firecrackerJobs interface {
	CreateFirecrackerJob(context.Context, any) (*leadership.FirecrackerJob, error)
	DeleteFirecrackerJob(context.Context, *leadership.FirecrackerJob) error
	ListSandboxPods(context.Context, string) ([]leadership.SandboxPod, error)
}

// launchFirecrackerJob takes a workspace already authenticated by the
// controller. The worker name comes from Kubernetes, never from the caller.
func launchFirecrackerJob(ctx context.Context, jobs firecrackerJobs, open execstream.Opener, profile podspec.Profile, workspace *leadership.SandboxPod, guest string, size int64, disk io.ReadCloser, leased bool, leader streamLeader) (_ *leadership.FirecrackerJob, err error) {
	handedOff := false
	defer func() {
		if !handedOff {
			_ = disk.Close()
		}
	}()
	manifest, err := profile.FirecrackerJob(workspace.Metadata.Name, workspace.Metadata.UID, guest)
	if err != nil {
		return nil, err
	}
	if leased {
		metadata := manifest["metadata"].(podspec.Object)
		metadata["annotations"] = podspec.Object{firecrackerExpiryAnnotation: time.Now().Add(firecrackerLeaseDuration).UTC().Format(time.RFC3339Nano)}
		metadata["labels"].(map[string]string)[firecrackerLeaseLabel] = "true"
	}
	job, err := createFirecrackerJob(ctx, jobs, manifest, leased, leader)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			err = errors.Join(err, jobs.DeleteFirecrackerJob(cleanup, job))
		}
	}()
	worker, err := waitFirecrackerWorker(ctx, jobs, job)
	if err != nil {
		return nil, err
	}
	handedOff = true
	if err := sendFirecrackerDisk(ctx, open, worker, guest, size, disk); err != nil {
		return nil, err
	}
	return job, nil
}

// Keep the mutation permit for the Job write, not the worker scheduling or
// disk transfer, which can run for the duration of a launch request.
func createFirecrackerJob(ctx context.Context, jobs firecrackerJobs, manifest podspec.Object, leased bool, leader streamLeader) (*leadership.FirecrackerJob, error) {
	if leased {
		release, ok := leader.EnterMutation(ctx)
		if !ok {
			return nil, &Refusal{Status: 503, Message: "Controller is not the active leader."}
		}
		defer release()
	}
	return jobs.CreateFirecrackerJob(ctx, manifest)
}

func waitFirecrackerWorker(ctx context.Context, jobs firecrackerJobs, job *leadership.FirecrackerJob) (string, error) {
	if job.Metadata.UID == "" || job.Metadata.Name == "" {
		return "", errors.New("Firecracker Job identity is missing")
	}
	selector := "batch.kubernetes.io/controller-uid=" + job.Metadata.UID
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		pods, err := jobs.ListSandboxPods(ctx, selector)
		if err != nil {
			return "", err
		}
		for _, pod := range pods {
			if pod.Metadata.DeletionTimestamp != nil || !slices.ContainsFunc(pod.Metadata.Owners, func(owner leadership.Owner) bool {
				return owner.Controller && owner.Kind == "Job" && owner.UID == job.Metadata.UID && owner.Name == job.Metadata.Name
			}) {
				continue
			}
			switch pod.Status.Phase {
			case "Running":
				return pod.Metadata.Name, nil
			case "Failed", "Succeeded":
				return "", errors.New("Firecracker worker exited before disk transfer")
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}
