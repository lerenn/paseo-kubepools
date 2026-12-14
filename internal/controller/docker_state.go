package controller

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

const (
	dockerStateMaxClaims = 13
	dockerStatePrincipal = "paseo-daemon-anyshift-stack"
	dockerStateClass     = "lg-anyshift-nvme-x1-immediate-delete"
	dockerStateSize      = "64Gi"
	dockerStateOwner     = "paseo.dev/docker-state-owner"
	dockerStateTeardown  = "paseo.dev/docker-state-teardown"
)

var dockerStateSandboxName = regexp.MustCompile(`^sbx-[0-9a-f]{32}$`)

type dockerStateClient interface {
	ListDockerStateClaims(context.Context) ([]leadership.DockerStateClaim, error)
	GetDockerStateClaim(context.Context, string) (*leadership.DockerStateClaim, error)
	CreateDockerStateClaim(context.Context, *leadership.DockerStateClaim) error
	MarkDockerStateClaim(context.Context, *leadership.DockerStateClaim, string) error
	DeleteDockerStateClaim(context.Context, *leadership.DockerStateClaim) error
}

type dockerStateCanary struct {
	sandbox, owner string
	client         dockerStateClient
	limit          *int
}

func (d dockerStateCanary) forWorkspace(name, principal string) (dockerStateCanary, bool) {
	if name == d.sandbox && d.sandbox != "" {
		return d, true
	}
	if d.limit != nil && principal == dockerStatePrincipal && dockerStateSandboxName.MatchString(name) {
		d.sandbox = name
		return d, true
	}
	return d, false
}

func (c *Controller) prepareDockerState(ctx context.Context, d dockerStateCanary, manifest *podManifest) error {
	if d.limit == nil {
		return d.prepare(ctx, manifest)
	}
	// The leader serializes the quota check and create across workspace locks.
	release, err := c.locks.acquire(ctx, "docker-state-allocation")
	if err != nil {
		return err
	}
	defer release()
	claim, err := d.claim(ctx)
	if err != nil {
		return err
	}
	if claim == nil {
		claims, err := d.client.ListDockerStateClaims(ctx)
		if err != nil {
			return err
		}
		count := 0
		for _, claim := range claims {
			name, named := strings.CutSuffix(claim.Metadata.Name, "-docker-state")
			if named && dockerStateSandboxName.MatchString(name) {
				count++
			}
		}
		if count >= *d.limit {
			return &Refusal{Status: 503, Retry: true, Message: "Stack Docker state storage is at capacity. Retry after a sandbox retires."}
		}
	}
	return d.prepare(ctx, manifest)
}

func (d dockerStateCanary) name() string { return d.sandbox + "-docker-state" }

func (d dockerStateCanary) claim(ctx context.Context) (*leadership.DockerStateClaim, error) {
	claim, err := d.client.GetDockerStateClaim(ctx, d.name())
	if err != nil || claim == nil {
		return claim, err
	}
	spec := claim.Spec
	if claim.Metadata.Annotations[dockerStateOwner] != d.owner || claim.Metadata.UID == "" ||
		claim.Metadata.ResourceVersion == "" || len(claim.Metadata.Owners) != 0 ||
		spec.StorageClass != dockerStateClass || spec.VolumeMode != "Filesystem" ||
		!slices.Equal(spec.AccessModes, []string{"ReadWriteOncePod"}) ||
		spec.Resources.Requests["storage"] != dockerStateSize {
		return nil, errors.New("unexpected Docker state claim identity or configuration")
	}
	return claim, nil
}

func (d dockerStateCanary) prepare(ctx context.Context, manifest *podManifest) error {
	pod, ok := manifest.object.(podspec.Pod)
	if !ok || !podspec.UseDockerStateClaim(pod, d.name()) {
		return errors.New("Docker storage canary requires the Docker sidecar")
	}
	claim, err := d.claim(ctx)
	if err != nil {
		return err
	}
	if claim == nil {
		claim = &leadership.DockerStateClaim{Metadata: leadership.Metadata{
			Name: d.name(), Annotations: map[string]string{dockerStateOwner: d.owner},
		}}
		claim.Spec.StorageClass = dockerStateClass
		claim.Spec.VolumeMode = "Filesystem"
		claim.Spec.AccessModes = []string{"ReadWriteOncePod"}
		claim.Spec.Resources.Requests = map[string]string{"storage": dockerStateSize}
		if err := d.client.CreateDockerStateClaim(ctx, claim); err != nil && !errors.Is(err, leadership.ErrConflict) {
			return err
		}
		claim, err = d.claim(ctx)
		if err != nil {
			return err
		}
	}
	if claim == nil || claim.Metadata.DeletionTimestamp != nil || claim.Metadata.Annotations[dockerStateTeardown] == "true" {
		return &Refusal{Status: 409, Message: "Docker state teardown is still pending."}
	}
	return nil
}

// A recorded stop survives a controller restart. A missing Pod alone is not
// evidence of teardown because eviction and replacement also remove the Pod.
func (c *Controller) reconcileDockerState(ctx context.Context) error {
	d := c.dockerState
	if d.limit == nil {
		return c.reconcileDockerStateClaim(ctx, d)
	}
	claims, err := d.client.ListDockerStateClaims(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, claim := range claims {
		name, ok := strings.CutSuffix(claim.Metadata.Name, "-docker-state")
		if !ok || !dockerStateSandboxName.MatchString(name) ||
			claim.Metadata.Annotations[dockerStateOwner] != d.owner ||
			claim.Metadata.Annotations[dockerStateTeardown] != "true" {
			continue
		}
		d.sandbox = name
		failures = append(failures, c.reconcileDockerStateClaim(ctx, d))
	}
	return errors.Join(failures...)
}

func (c *Controller) reconcileDockerStateClaim(ctx context.Context, d dockerStateCanary) error {
	release, err := c.locks.acquire(ctx, d.sandbox)
	if err != nil {
		return err
	}
	defer release()
	return c.finishDockerStateTeardown(ctx, d)
}

func (c *Controller) finishDockerStateTeardown(ctx context.Context, d dockerStateCanary) error {
	claim, err := d.claim(ctx)
	if err != nil || claim == nil || claim.Metadata.Annotations[dockerStateTeardown] != "true" || claim.Metadata.DeletionTimestamp != nil {
		return err
	}
	pod, err := c.client.GetSandbox(ctx, d.sandbox)
	if err != nil {
		return err
	}
	if pod != nil {
		if pod.Metadata.DeletionTimestamp != nil {
			return nil
		}
		if !c.writers.owns(pod, pod.Metadata.Labels[principalLabel]) {
			return errors.New("Docker state teardown found a foreign sandbox")
		}
		return c.client.DeleteSandbox(ctx, pod, false)
	}
	if c.writers.busy(d.sandbox) {
		return nil
	}
	bound, err := c.store.BoundPod(d.sandbox)
	if err != nil || bound != "" {
		return err
	}
	return d.client.DeleteDockerStateClaim(ctx, claim)
}
