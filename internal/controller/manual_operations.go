package controller

import (
	"context"
	"encoding/json"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
	"slices"
)

type parkingView struct {
	parking.Snapshot
	record   parkingRecord
	seq      int
	pod      *leadership.SandboxPod
	manifest podManifest
}

func (c *Controller) noPriorEngine(ctx context.Context, name string) error {
	if c.dockerState.client == nil {
		return errParkingUnavailable
	}
	claim, err := c.dockerState.client.GetDockerStateClaim(ctx, name+"-docker-state")
	if err != nil || claim != nil {
		return errParkingUnavailable
	}
	r, _, err := c.parkingRecord(name)
	if err != nil || r.Launch.Persistent {
		return errParkingUnavailable
	}
	return nil
}

func (l localParking) Lookup(ctx context.Context, principal, name, id string) (parking.Snapshot, error) {
	unlock, err := l.c.lockWorkspace(ctx, name)
	if err != nil {
		return parking.Snapshot{}, err
	}
	defer unlock()
	v, err := l.observe(ctx, principal, name, id)
	return v.Snapshot, err
}

func (l localParking) observe(ctx context.Context, principal, name, id string) (parkingView, error) {
	c := l.c
	var v parkingView
	r, n, err := c.parkingRecord(name)
	if err != nil || n != 0 && r.Launch.Principal != principal {
		return v, errParkingUnavailable
	}
	v.record, v.seq = r, n
	v.Sandbox, v.Principal, v.Profile = name, principal, r.Launch.Profile
	v.Revision = revision([]any{n, r})
	latest := len(r.History) - 1
	if id != "" {
		index := slices.IndexFunc(r.History, func(op parking.Operation) bool { return op.ID == id })
		if index < 0 {
			return v, errParkingUnavailable
		}
		v.Operation = &r.History[index]
		if index < latest {
			if v.Operation.Action == "park" {
				v.State = "parked"
			} else {
				v.State = "running"
			}
			return v, nil
		}
	}
	pod, err := c.client.GetSandbox(ctx, name)
	if err != nil {
		return v, err
	}
	v.pod = pod
	if n != 0 && r.State != "running" {
		v.Operation = &r.History[latest]
		v.State = r.State
		if r.State == "restoring" {
			return v, nil
		}
		v.HoldReason = "retirement_unconfirmed"
		if pod != nil {
			return v, nil
		}
		inode, err := c.store.SessionInode(name, "")
		if err != nil || inode != r.Launch.Session {
			return v, nil
		}
		v.State = "parked"
		v.HoldReason = "queue_unavailable"
	} else {
		if pod == nil || !c.writers.owns(pod, principal) {
			return v, errParkingUnavailable
		}
		v.Profile = pod.Metadata.Annotations[profileAnnotation]
		v.State = "running"
		v.Revision = revision([]any{v.Revision, pod.Metadata.UID, pod.Metadata.ResourceVersion})
		if id != "" {
			if r.Launch.PodUID != pod.Metadata.UID {
				return v, errParkingUnavailable
			}
			if !podStatus(pod).Ready {
				v.State = "restoring"
			}
			return v, nil
		}
		v.HoldReason = "activity_unverified"
		known, ok := c.fresh.Load(name)
		if !ok || pod.Status.Phase != "Running" || !podStatus(pod).Ready || c.stale(pod, principal, name) != nil {
			return v, nil
		}
		r.Launch = known.(coldLaunch)
		if !r.Launch.matches(c, pod) || r.Launch.Principal != principal || r.Launch.Profile != v.Profile {
			return v, nil
		}
		inode, err := c.store.SessionInode(name, name)
		if err != nil || inode != r.Launch.Session {
			return v, nil
		}
	}
	profile, ok := c.profile(principal, v.Profile)
	if !ok || !c.live(ctx, name) || c.replacements.has(name) {
		return v, nil
	}
	if held, err := c.replacements.handoffFor(name); err != nil || held != nil {
		return v, nil
	}
	desired, _, err := r.Launch.render(c, profile)
	if err != nil || pod != nil && !r.Launch.layout(c, pod, desired, profile) {
		return v, nil
	}
	if profile.docker && !r.Launch.Persistent && c.noPriorEngine(ctx, name) != nil {
		return v, nil
	}
	pins, err := r.Launch.claims(ctx, c, desired, false)
	if err != nil || !c.live(ctx, name) {
		return v, nil
	}
	r.Launch.Claims = pins
	v.record, v.manifest = r, desired
	v.HoldReason = ""
	v.CanPark = id == "" && v.State == "running"
	v.CanRequeue = id == "" && v.State == "parked"
	return v, nil
}

func (l localParking) Apply(ctx context.Context, principal, name string, op parking.Operation) error {
	c := l.c
	unlock, err := c.lockWorkspace(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	v, err := l.observe(ctx, principal, name, "")
	if err != nil || !v.Matches(principal, name, "") || v.Revision != op.ExpectedRevision || op.ID == "" || slices.ContainsFunc(v.record.History, func(old parking.Operation) bool { return old.ID == op.ID }) {
		return errParkingUnavailable
	}
	profile, ok := c.profile(principal, v.Profile)
	if !ok {
		return errParkingUnavailable
	}
	v.record.History = append(v.record.History, op)
	commit := func(state string) error {
		v.record.State = state
		data, err := json.Marshal(v.record)
		if err != nil || !c.live(ctx, name) {
			return errParkingUnavailable
		}
		if err = c.store.AppendParking(name, v.seq, data); err != nil {
			return err
		}
		v.seq++
		return nil
	}
	switch {
	case op.Action == "park" && v.CanPark:
		if profile.firecrackerImage != "" && !c.unusedVM(ctx, v.pod) {
			return errParkingUnavailable
		}
		if err := commit("parking"); err != nil {
			return err
		}
		c.fresh.Delete(name)
		if !c.live(ctx, name) {
			return errParkingUnavailable
		}
		// Normal graceful termination, conditional on both UID and resourceVersion.
		// The existing writer finalizer completes session retirement asynchronously.
		return c.client.DeleteSandbox(ctx, v.pod, true)
	case op.Action == "requeue" && v.CanRequeue:
		return l.restore(ctx, &v, profile, commit)
	default:
		return errParkingUnavailable
	}
}

// A rejected or ambiguous create holds the journal at restoring. Never clean
// an existing slot, create a claim, replay a Launch, or start a command here.
func (l localParking) restore(ctx context.Context, v *parkingView, profile controllerProfile, commit func(string) error) error {
	c := l.c
	name := v.Sandbox
	r := &v.record.Launch
	desired := v.manifest
	if c.directExecImage != "" {
		// Direct exec adds fresh per-Pod material only to the launch manifest.
		rebuilt, _, err := r.render(c, profile)
		if err != nil {
			return err
		}
		desired = rebuilt
		if err = configureDirectExec(&desired, c.directExecImage); err != nil {
			return err
		}
	}
	if err := commit("restoring"); err != nil {
		return err
	}
	defer c.store.Created(name)
	if err := c.store.PrepareSlot(name); err != nil {
		return err
	}
	if inode, err := c.store.SessionInode(name, ""); err != nil || inode != r.Session {
		return errParkingUnavailable
	}
	if current, err := c.client.GetSandbox(ctx, name); err != nil || current != nil {
		return errParkingUnavailable
	}
	if _, err := r.claims(ctx, c, v.manifest, false); err != nil {
		return err
	}
	if !c.live(ctx, name) {
		return errParkingUnavailable
	}
	created, err := c.client.CreateSandbox(ctx, desired.object)
	if err != nil || created == nil || created.Metadata.UID == r.PodUID {
		return errParkingUnavailable
	}
	r.PodUID = created.Metadata.UID
	if !r.layout(c, created, v.manifest, profile) {
		return errParkingUnavailable
	}
	if _, err := r.claims(ctx, c, v.manifest, false); err != nil {
		return err
	}
	if !c.live(ctx, name) {
		return errParkingUnavailable
	}
	if err := c.store.RestoreSlot(name, r.Session); err != nil {
		return err
	}
	if err := commit("running"); err != nil {
		return err
	}
	c.fresh.Store(name, *r)
	c.touch(name, 0)
	return nil
}
