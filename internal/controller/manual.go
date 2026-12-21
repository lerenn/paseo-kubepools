package controller

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/sessionstorage"
)

// Enrollment is limited to cold Pods created under this leader. The durable
// parking record allows an explicit return after a leadership change.
type localParking struct{ c *Controller }
type coldLaunch struct {
	Principal, Sandbox, Profile, ServiceUID, PodUID, Shape string
	Session                                                uint64
	Temporary                                              []string
	Request                                                map[string]json.RawMessage
	Labels                                                 map[string]string
	Claims                                                 map[string]claimPin
}

type parkingRecord struct {
	Jobs    []jobPin
	Launch  coldLaunch
	State   string
	History []parking.Operation
}

func configureManual(h *Handler, c *Controller, mode, origin, directory string) (*Handler, error) {
	if mode == "" {
		return configureParking(h, origin, directory)
	}
	if mode != "local" || origin != "" || directory != "" || h.allowDirect || h.leader == nil || c.leader == nil || c.store == nil || c.writers.serviceUID == "" {
		return nil, errors.New("local parking requires leadership, durable sessions and gateway-only access without an external backend")
	}
	c.manual = true
	c.writers.retirementAllowed = c.retirementAllowed
	return h.WithParkingBackend(localParking{c}), nil
}

func (c *Controller) parkingRecord(name string) (parkingRecord, int, error) {
	var r parkingRecord
	data, n, err := c.store.Parking(name)
	if err != nil || n == 0 {
		return r, n, err
	}
	if json.Unmarshal(data, &r) != nil || r.Launch.Sandbox != name || r.Launch.ServiceUID != c.writers.serviceUID || r.Launch.PodUID == "" {
		return r, n, errParkingUnavailable
	}
	// Before the first Park, a running Pod can have Job receipts only.
	if len(r.History) == 0 {
		if r.State != "running" || len(r.Jobs) == 0 {
			return r, n, errParkingUnavailable
		}
	} else if r.Launch.Session == 0 {
		return r, n, errParkingUnavailable
	}
	switch r.State {
	case "parking", "restoring", "running":
	default:
		return r, n, errParkingUnavailable
	}
	return r, n, nil
}

func (c *Controller) parked(name string) bool {
	if c.store == nil || name == "" {
		return false
	}
	r, n, err := c.parkingRecord(name)
	return err != nil || n != 0 && r.State != "running"
}

// Removing the session finalizer also unlocks reuse of the physical name.
// Each container must have positive termination evidence before this point.
func (c *Controller) retirementAllowed(ctx context.Context, p *leadership.SandboxPod) bool {
	name := p.Metadata.Name
	r, n, err := c.parkingRecord(name)
	if err != nil {
		return false
	}
	if n == 0 || r.State == "running" {
		return true
	}
	if r.State != "parking" || p.Metadata.UID != r.Launch.PodUID || !p.SessionWriterStopped() || !c.jobsGone(ctx, r.Jobs) {
		return false
	}
	for _, container := range p.Spec.Containers {
		if !slices.ContainsFunc(p.Status.ContainerStatuses, func(cs leadership.ContainerStatus) bool {
			t := cs.State.Terminated
			return cs.Name == container.Name && t != nil && t.Reason != "ContainerStatusUnknown" && (t.ContainerID != "" || cs.ContainerID != "")
		}) {
			return false
		}
	}
	return true
}

func (c *Controller) live(ctx context.Context, name string) bool {
	return ctx.Err() == nil && c.leader != nil && c.leader.Accepting() && !c.writers.busy(name) && c.activityFor(name).active == 0
}

func (c *Controller) freshLaunch(ctx context.Context, call Request, pod *leadership.SandboxPod) {
	name := c.workspaceName(call)
	c.fresh.Delete(name)
	r := coldLaunch{Principal: call.Principal, Sandbox: name, Profile: call.Profile, PodUID: pod.Metadata.UID, ServiceUID: c.writers.serviceUID, Request: make(map[string]json.RawMessage), Labels: launchAnnotations(call.Identity)}
	profile, ok := c.profile(r.Principal, r.Profile)
	if !ok || !r.matches(c, pod) {
		return
	}
	// Store only the validated worktree layout and SSH file names. Never save
	// the request, environment, rendered Pod or transport credentials.
	for _, k := range []string{"root", "git", "gitDir", "ssh"} {
		if v, ok := call.Body[k]; ok {
			r.Request[k] = slices.Clone(v)
		}
	}
	var err error
	r.Session, err = c.store.SessionInode(name, name)
	if err != nil || r.Session == 0 {
		return
	}
	m, shape, err := r.render(c, profile)
	if err != nil || !r.layout(c, pod, m) {
		return
	}
	r.Claims, err = r.claims(ctx, c, m, true)
	if err != nil {
		return
	}
	spec, err := m.storage()
	if err != nil {
		return
	}
	for _, raw := range spec.Volumes {
		v, err := classify(raw)
		if err != nil {
			return
		}
		if v.Kind == "ephemeral" {
			r.Temporary = append(r.Temporary, name+"-"+v.Name)
		}
	}
	r.Shape = shape
	c.fresh.Store(name, r)
}

func (r coldLaunch) matches(c *Controller, p *leadership.SandboxPod) bool {
	if p == nil || p.Metadata.Name != r.Sandbox || r.PodUID == "" || p.Metadata.UID != r.PodUID || p.Metadata.ResourceVersion == "" || p.Metadata.DeletionTimestamp != nil || !c.writers.owns(p, r.Principal) || r.ServiceUID != c.writers.serviceUID || p.Metadata.Labels[poolLabel] != "" || p.Metadata.Labels[assignmentLabel] != "" || !slices.Contains(p.Metadata.Finalizers, sessionstorage.Finalizer) || p.Metadata.Annotations[profileAnnotation] != r.Profile {
		return false
	}
	return slices.ContainsFunc(p.Metadata.Owners, func(o leadership.Owner) bool {
		return o.Kind == "Service" && o.Name == c.writers.serviceName && o.UID == r.ServiceUID
	})
}

func (r coldLaunch) render(c *Controller, profile controllerProfile) (podManifest, string, error) {
	desired, err := profile.build(r.Sandbox, r.Principal, r.Request, c.mounts.effective(r.Principal, r.Profile, profile.optional))
	if err != nil {
		return desired, "", err
	}
	maps.Copy(desired.annotations, r.Labels)
	pod, ok := desired.object.(podspec.Pod)
	if !ok {
		return desired, "", errParkingUnavailable
	}
	digest := revision(pod)
	if r.Shape != "" && r.Shape != digest {
		return desired, "", errParkingUnavailable
	}
	return desired, digest, nil
}
