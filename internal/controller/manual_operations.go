package controller

import (
	"context"
	"slices"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
)

type parkingView struct {
	parking.Snapshot
	record   parkingRecord
	seq      int
	pod      *leadership.WorkspacePod
	manifest podManifest
}

// Under the workspace lock, after resolving the physical Pod and warm assignment,
// distinguish an unbound session from a missing target. A running journal entry
// survives ordinary retirement. It is neither a live Pod nor a Park receipt.
func (c *Controller) retiredSession(ctx context.Context, principal, pool, name string) bool {
	if !c.live(ctx, name) || c.replacements.has(name) {
		return false
	}
	if held, err := c.replacements.handoffFor(name); err != nil || held != nil {
		return false
	}
	inode, err := c.store.SessionInode(name, "")
	if err != nil || inode == 0 {
		return false
	}
	r, n, err := c.parkingRecord(name)
	if err != nil {
		return false
	}
	if n != 0 {
		if r.State != "running" || r.Launch.Principal != principal || r.Launch.Pool != pool ||
			r.Launch.Session != 0 && r.Launch.Session != inode ||
			!parking.CompletedCycles(r.History) {
			return false
		}
		for _, job := range r.Jobs {
			if job.Pod != name || job.ParentUID != r.Launch.PodUID || job.Name == "" || job.UID == "" || job.Label == "" {
				return false
			}
		}
		if !c.jobsGone(ctx, r.Jobs) || !r.Launch.temporaryGone(ctx, c) {
			return false
		}
	}
	return c.live(ctx, name)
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
	resolved, pod, err := c.resolveInstance(ctx, principal, name)
	if err != nil || resolved != name || pod != nil && pod.Metadata.Name != name {
		return v, errParkingUnavailable
	}
	r, n, err := c.parkingRecord(name)
	if err != nil || n != 0 && r.Launch.Principal != principal {
		return v, errParkingUnavailable
	}
	v.record, v.seq = r, n
	v.Sandbox, v.Principal, v.Pool = name, principal, r.Launch.Pool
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
	v.pod = pod
	if n != 0 && r.State != "running" {
		v.Operation = &r.History[latest]
		v.State = r.State
		if r.State == "restoring" {
			return v, nil
		}
		v.HoldReason = "retirement_unconfirmed"
		if pod != nil || !c.jobsGone(ctx, r.Jobs) || !r.Launch.temporaryGone(ctx, c) {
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
		v.Pool = pod.Metadata.Annotations[poolAnnotation]
		v.State = "running"
		v.Revision = revision([]any{v.Revision, pod.Metadata.UID, pod.Metadata.ResourceVersion})
		if id != "" && r.Launch.PodUID != pod.Metadata.UID {
			return v, errParkingUnavailable
		}
		if pod.Status.Phase != "Running" || !podStatus(pod).Ready || pod.Metadata.DeletionTimestamp != nil {
			if latest < 0 || r.Launch.PodUID != pod.Metadata.UID {
				return v, errParkingUnavailable
			}
			v.State = "restoring"
			v.Operation = &r.History[latest]
			return v, nil
		}
		if id != "" {
			return v, nil
		}
		v.HoldReason = "activity_unverified"
		known, ok := c.fresh.Load(name)
		if !ok || c.stale(pod, principal, name) != nil {
			return v, nil
		}
		if !r.reconcileJobs(ctx, c, pod) {
			return v, nil
		}
		r.Launch = known.(coldLaunch)
		if !r.Launch.matches(c, pod) || r.Launch.Principal != principal || r.Launch.Pool != v.Pool {
			return v, nil
		}
		inode, err := c.store.SessionInode(name, name)
		if err != nil || inode != r.Launch.Session {
			return v, nil
		}
	}
	pool, ok := c.pool(principal, v.Pool)
	if !ok || !c.live(ctx, name) || c.replacements.has(name) {
		return v, nil
	}
	if held, err := c.replacements.handoffFor(name); err != nil || held != nil {
		return v, nil
	}
	desired, _, err := r.Launch.render(c, pool)
	if err != nil || pod != nil && !r.Launch.layout(c, pod, desired) {
		return v, nil
	}
	pins, err := r.Launch.claims(ctx, c, desired, false)
	if err != nil || !c.live(ctx, name) {
		return v, nil
	}
	r.Launch.Claims = pins
	if v.State == "running" && len(r.Jobs) > 0 {
		if _, err := c.ownedJobs(ctx, name, r.Launch.PodUID, r.Jobs); err != nil {
			return v, nil
		}
	}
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
	v.record.History = append(v.record.History, op)
	commit := func(state string) error {
		v.record.State = state
		if !c.live(ctx, name) {
			return errParkingUnavailable
		}
		if err = c.record(ctx, name, v.seq, v.record); err != nil {
			return err
		}
		v.seq++
		return nil
	}
	switch {
	case op.Action == "park" && v.CanPark:
		if _, err = v.record.Launch.claims(ctx, c, v.manifest, false); err != nil {
			return err
		}
		if err := commit("parking"); err != nil {
			return err
		}
		c.fresh.Delete(name)
		uid := v.pod.Metadata.UID
		if err := c.streams.stop(ctx, uid); err != nil {
			return err
		}
		jobs, err := c.ownedJobs(ctx, name, uid, v.record.Jobs)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			if !c.live(ctx, name) {
				return errParkingUnavailable
			}
			if err = c.jobs.DeleteTemporaryJob(ctx, job); err != nil {
				return err
			}
		}
		if _, err = v.record.Launch.claims(ctx, c, v.manifest, false); err != nil {
			return err
		}
		if !c.live(ctx, name) {
			return errParkingUnavailable
		}
		// Normal graceful termination, conditional on both UID and resourceVersion.
		// The existing writer finalizer completes session retirement asynchronously.
		return c.client.DeleteWorkspace(ctx, v.pod, true)
	case op.Action == "requeue" && v.CanRequeue:
		return l.restore(ctx, &v, commit)
	default:
		return errParkingUnavailable
	}
}

// A rejected or ambiguous create holds the journal at restoring. Never clean
// an existing slot, create a claim, replay a Launch, or start a command here.
func (l localParking) restore(ctx context.Context, v *parkingView, commit func(string) error) error {
	c := l.c
	name := v.Sandbox
	r := &v.record.Launch
	desired := v.manifest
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
	if current, err := c.client.GetWorkspace(ctx, name); err != nil || current != nil {
		return errParkingUnavailable
	}
	if _, err := r.claims(ctx, c, v.manifest, false); err != nil {
		return err
	}
	if !r.temporaryGone(ctx, c) || !c.jobsGone(ctx, v.record.Jobs) || !c.live(ctx, name) {
		return errParkingUnavailable
	}
	created, err := c.client.CreateWorkspace(ctx, desired.object)
	if err != nil || created == nil || created.Metadata.UID == r.PodUID {
		return errParkingUnavailable
	}
	r.PodUID = created.Metadata.UID
	v.record.Jobs = nil
	if !r.layout(c, created, v.manifest) {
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
