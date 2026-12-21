package controller

import (
	"context"
	"errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	"regexp"
	"slices"
	"strings"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

const (
	dockerStateOwner    = "paseo.dev/docker-state-owner"
	dockerStateTeardown = "paseo.dev/docker-state-teardown"
)

var dockerStateSandboxName = regexp.MustCompile(`^sbx-[0-9a-f]{32}$`)

type dockerStateClient interface {
	ListDockerStateClaims(context.Context) ([]leadership.DockerStateClaim, error)
	GetDockerStateClaim(context.Context, string) (*leadership.DockerStateClaim, error)
	CreateDockerStateClaim(context.Context, *leadership.DockerStateClaim) error
	MarkDockerStateClaim(context.Context, *leadership.DockerStateClaim, string) error
	DeleteDockerStateClaim(context.Context, *leadership.DockerStateClaim) error
}

type dockerStorage struct {
	sandbox, owner, class, size, scratch string
	client                               dockerStateClient
	fleet                                bool
}

func (d dockerStorage) forWorkspace(name, principal string) (dockerStorage, bool) {
	if d.fleet && principal != "" && dockerStateSandboxName.MatchString(name) {
		d.sandbox = name
		return d, true
	}
	return d, false
}

func (d dockerStorage) name() string { return d.sandbox + "-docker-state" }

func (d dockerStorage) claim(ctx context.Context) (*leadership.DockerStateClaim, error) {
	claim, err := d.client.GetDockerStateClaim(ctx, d.name())
	if err != nil || claim == nil {
		return claim, err
	}
	if claim.Metadata.Name != d.name() {
		return nil, errors.New("incorrect claim name")
	}
	spec := claim.Spec
	if claim.Metadata.Annotations[dockerStateOwner] != d.owner || claim.Metadata.UID == "" ||
		claim.Metadata.ResourceVersion == "" || len(claim.Metadata.Owners) != 0 ||
		spec.StorageClass != d.class || spec.VolumeMode != "Filesystem" ||
		!slices.Equal(spec.AccessModes, []string{"ReadWriteOncePod"}) ||
		spec.Resources.Requests["storage"] != d.size {
		return nil, errors.New("unexpected Docker state claim identity or configuration")
	}
	return claim, nil
}

func (d dockerStorage) prepare(ctx context.Context, manifest *podManifest) error {
	pod, ok := manifest.object.(podspec.Pod)
	if !ok || !podspec.UseDockerStateClaim(pod, d.name(), d.scratch) {
		return errors.New("Retained Docker storage requires the Docker sidecar")
	}
	claim, err := d.claim(ctx)
	if err != nil {
		return err
	}
	if claim == nil {
		claim = &leadership.DockerStateClaim{Metadata: leadership.Metadata{
			Name: d.name(), Annotations: map[string]string{dockerStateOwner: d.owner},
		}}
		claim.Spec.StorageClass = d.class
		claim.Spec.VolumeMode = "Filesystem"
		claim.Spec.AccessModes = []string{"ReadWriteOncePod"}
		claim.Spec.Resources.Requests = map[string]string{"storage": d.size}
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
	if !d.fleet {
		return nil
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

func (c *Controller) reconcileDockerStateClaim(ctx context.Context, d dockerStorage) error {
	release, err := c.locks.acquire(ctx, d.sandbox)
	if err != nil {
		return err
	}
	defer release()
	if c.parked(d.sandbox) {
		return nil
	}
	return c.finishDockerStateTeardown(ctx, d)
}

func (c *Controller) finishDockerStateTeardown(ctx context.Context, d dockerStorage) error {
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

func (cfg controllerConfig) validateStorage(leader bool) error {
	if !cfg.DockerStateFleet {
		return nil
	}
	size, err := resource.ParseQuantity(cfg.DockerStateStorageSize)
	if !leader || len(validation.IsDNS1123Subdomain(cfg.DockerStateStorageClass)) != 0 || err != nil || size.Sign() <= 0 || size.String() != cfg.DockerStateStorageSize {
		return errors.New("dockerStateFleet requires leadership, a storage class and a canonical positive storage size")
	}
	if raw := cfg.DockerStateEphemeralRequest; raw != "" {
		if q, err := resource.ParseQuantity(raw); err != nil || q.Sign() <= 0 {
			return errors.New("invalid Docker scratch request")
		}
	}
	return nil
}
