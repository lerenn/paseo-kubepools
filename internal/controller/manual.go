package controller

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

var errParkingUnavailable = errors.New("parking authority unavailable")

type localParking struct{ c *Controller }

// Every restore uses the logical workspace slot, even when the writer
// being retired was claimed from a separate physical reservation.
type warmSource struct{ Pod, Reservation string }

type coldLaunch struct {
	Principal, Sandbox        string
	Pool                      string `json:"Profile"`
	ServiceUID, PodUID, Shape string
	Session                   uint64
	Temporary                 []string
	Request                   map[string]json.RawMessage
	Labels                    map[string]string
	Claims                    map[string]claimPin
	Stamp                     string      `json:",omitempty"`
	Warm                      *warmSource `json:",omitempty"`
}

type parkingRecord struct {
	Jobs    []jobPin
	Launch  coldLaunch
	State   string
	History []parking.Operation
	// A later ordinary launch must not supply readiness for an earlier Resume.
	Prior int            `json:",omitempty"`
	Ready []readyReceipt `json:",omitempty"`
}

func configureManual(h *Handler, c *Controller) (*Handler, error) {
	if h.allowDirect || h.leader == nil || c.leader == nil || c.store == nil || c.writers.serviceName == "" || c.writers.serviceUID == "" {
		return nil, errors.New("parking requires leadership, durable sessions and Gateway-only access")
	}
	c.writers.retirementAllowed = c.retirementAllowed
	h.parking = localParking{c}
	return h, nil
}

func (c *Controller) parkingRecord(name string) (parkingRecord, int, error) {
	var r parkingRecord
	data, n, err := c.store.Parking(name)
	if err != nil || n == 0 {
		return r, n, err
	}
	if !decodeRecord(data, &r) || r.Launch.Sandbox != name || r.Launch.ServiceUID != c.writers.serviceUID || r.Launch.PodUID == "" {
		return r, n, errParkingUnavailable
	}
	// A Job intent before the first Park is a fence, never a launch receipt.
	if !r.Launch.pinned() {
		if len(r.History) != 0 || r.State != "running" || len(r.Jobs) == 0 ||
			r.Launch.Session != 0 || r.Launch.Shape != "" || r.Launch.Stamp != "" || r.Launch.Warm != nil ||
			r.Launch.Request != nil || r.Launch.Claims != nil || r.Launch.Temporary != nil || r.Launch.Labels != nil {
			return r, n, errParkingUnavailable
		}
	} else if len(r.History) == 0 && r.Launch.Stamp == "" {
		return r, n, errParkingUnavailable
	}
	if r.State != "running" {
		if len(r.History) == r.Prior {
			return r, n, errParkingUnavailable
		}
		for _, pin := range r.Launch.Claims {
			// A pending PVC can bind once before Park. A parked journal
			// must already name the exact volume that was released.
			if pin.Volume == "" {
				return r, n, errParkingUnavailable
			}
		}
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
func (c *Controller) retirementAllowed(ctx context.Context, p *leadership.WorkspacePod, check *retirementCheck) bool {
	name := slotWorkspace(p)
	if name == "" {
		_, assigned := p.Metadata.Labels[assignmentLabel]
		return p.Metadata.Labels[poolLabel] != "" && !assigned
	}
	principal := p.Metadata.Labels[principalLabel]
	_, current, err := c.resolveInstance(ctx, principal, name)
	if err != nil || current == nil || current.Metadata.UID != p.Metadata.UID ||
		current.Metadata.ResourceVersion != p.Metadata.ResourceVersion {
		return false
	}
	held, err := c.replacements.handoffFor(name)
	if err != nil || held == nil && check.pins != nil {
		return false
	}
	if held != nil && (held.Principal != principal || held.PodUID != p.Metadata.UID || held.PodName != p.Metadata.Name) {
		return false
	}
	r, n, err := c.parkingRecord(name)
	if err != nil || !c.compatibleAssignment(principal, name, p, r.Launch, useWriter) {
		return false
	}
	if n == 0 || r.State == "running" {
		if !r.Launch.pinned() {
			return held == nil
		}
		oldPins := r.Launch.Claims
		if held != nil && (held.PodUID != r.Launch.PodUID || held.PodName != r.Launch.physical() || !r.Launch.retained(ctx, c)) {
			return false
		}
		if c.store.CheckRetirement(name, p.Metadata.Name, r.Launch.Session) != nil {
			return false
		}
		if held == nil {
			return true
		}
		if !check.stopped {
			check.pins = r.Launch.Claims
			return true
		}
		if check.pins != nil && !maps.Equal(check.pins, r.Launch.Claims) {
			return false
		}
		_, err = c.commitBindings(ctx, r, n, oldPins)
		return err == nil && c.live(ctx, name)
	}
	if r.State != "parking" || !r.Launch.owner(c, p) || !p.SessionWriterStopped() || !c.jobsGone(ctx, r.Jobs) {
		return false
	}
	// A Park must still be restorable with the current selection after
	// restart, even if the session has already been moved out of the slot.
	pool, ok := c.pool(principal, r.Launch.Pool)
	if !ok {
		return false
	}
	desired, _, err := r.Launch.render(c, pool)
	if err != nil || r.Launch.verifyStorage(desired) != nil {
		return false
	}
	if _, err := r.Launch.claims(ctx, c, desired, false); err != nil {
		return false
	}
	if len(p.Spec.Containers) == 0 {
		return false
	}
	stopped := func(name string, statuses []leadership.ContainerStatus) bool {
		return slices.ContainsFunc(statuses, func(cs leadership.ContainerStatus) bool {
			t := cs.State.Terminated
			return cs.Name == name && t != nil && t.Reason != "ContainerStatusUnknown" && (t.ContainerID != "" || cs.ContainerID != "")
		})
	}
	for _, container := range p.Spec.Containers {
		if !stopped(container.Name, p.Status.ContainerStatuses) {
			return false
		}
	}
	for _, raw := range p.Spec.InitContainers {
		var init mountSet
		if json.Unmarshal(raw, &init) != nil || init.RestartPolicy != "" && !stopped(init.Name, p.Status.InitContainerStatuses) {
			return false
		}
	}
	return c.live(ctx, name) && c.store.CheckRetirement(name, p.Metadata.Name, r.Launch.Session) == nil && c.live(ctx, name)
}

func (c *Controller) live(ctx context.Context, name string) bool {
	return ctx.Err() == nil && c.leader != nil && c.leader.Accepting() && !c.writers.busy(name) && c.activityFor(name).active == 0
}

func (r coldLaunch) physical() string {
	if r.Warm != nil {
		return r.Warm.Pod
	}
	return r.Sandbox
}

func (r coldLaunch) pinned() bool {
	if r.Principal == "" || r.Pool == "" || r.Session == 0 || !tokenHash.MatchString(r.Shape) ||
		len(r.Request["root"]) == 0 || len(r.Request["git"]) == 0 || len(r.Claims) == 0 ||
		r.Stamp != "" && !tokenHash.MatchString(r.Stamp) {
		return false
	}
	for name, pin := range r.Claims {
		if name == "" || pin.UID == "" {
			return false
		}
	}
	return r.Warm == nil || r.Stamp != "" && workspaceid.Valid(r.Warm.Pod) &&
		r.Warm.Pod != r.Sandbox && reservationID.MatchString(r.Warm.Reservation)
}

func (r coldLaunch) owner(c *Controller, p *leadership.WorkspacePod) bool {
	return r.samePod(c, p) && slices.Contains(p.Metadata.Finalizers, sessionstorage.Finalizer)
}

// Physical identity alone does not establish an active session binding.
func (r coldLaunch) samePod(c *Controller, p *leadership.WorkspacePod) bool {
	if p == nil || p.Metadata.Name != r.physical() || slotWorkspace(p) != r.Sandbox ||
		r.PodUID == "" || p.Metadata.UID != r.PodUID || p.Metadata.ResourceVersion == "" ||
		!c.writers.owns(p, r.Principal) || r.ServiceUID != c.writers.serviceUID ||
		p.Metadata.Annotations[poolAnnotation] != r.Pool ||
		len(p.Metadata.Owners) != 1 {
		return false
	}
	o := p.Metadata.Owners[0]
	if o.APIVersion != "v1" || o.Kind != "Service" || o.Name != c.writers.serviceName || o.UID != r.ServiceUID {
		return false
	}
	labels := p.Metadata.Labels
	if r.Warm == nil {
		for _, k := range []string{poolLabel, assignmentLabel, reservationLabel} {
			if _, found := labels[k]; found {
				return false
			}
		}
		return true
	}
	return labels[poolLabel] == r.Pool && labels[assignmentLabel] == r.Sandbox && labels[reservationLabel] == r.Warm.Reservation
}

func (r coldLaunch) matches(c *Controller, p *leadership.WorkspacePod) bool {
	return r.owner(c, p) && p.Metadata.DeletionTimestamp == nil
}

func (r coldLaunch) render(c *Controller, pool controllerPool) (podManifest, string, error) {
	return r.renderSelected(pool, c.mounts.effective(r.Principal, r.Pool, pool.optional))
}

func (r coldLaunch) renderSelected(pool controllerPool, selected []mountMapping) (podManifest, string, error) {
	if !r.validSelection(pool, selected) {
		return podManifest{}, "", errParkingUnavailable
	}
	desired, err := pool.build(r.Sandbox, r.Principal, r.Request, selected)
	desired.selected = selected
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
