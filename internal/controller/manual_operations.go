package controller

import (
	"context"
	"maps"
	"slices"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
)

type parkingView struct {
	parking.Snapshot
	record    parkingRecord
	seq       int
	pod       *leadership.WorkspacePod
	manifest  podManifest
	temporary map[string]claimPin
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
		if !r.validJobGroup() {
			return false
		}
		if !r.Launch.writerGone(ctx, c) || !c.jobsGone(ctx, r.Jobs) || !r.Launch.temporaryGone(ctx, c) {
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
	if err != nil || resolved != name {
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
		// Current operations still require the live writer. Only a
		// superseded operation can use a persisted historical receipt.
		if index < latest || index < r.Prior {
			if v.Operation.Action == "park" {
				v.State = "parked"
			} else if r.confirmed(id) {
				v.State = "running"
			} else {
				return v, errParkingUnavailable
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
		if pod != nil || !r.Launch.writerGone(ctx, c) || !c.jobsGone(ctx, r.Jobs) || !r.Launch.temporaryGone(ctx, c) {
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
		if r.Launch.pinned() && pod.Metadata.UID != r.Launch.PodUID {
			// A targetless PUT can finish the move without a new receipt.
			// Never describe an unbound candidate as running.
			inode, err := c.store.SessionInode(name, pod.Metadata.Name)
			if err != nil || inode != r.Launch.Session {
				return v, errParkingUnavailable
			}
		}
		v.Pool = pod.Metadata.Annotations[poolAnnotation]
		v.State = "running"
		v.Revision = revision([]any{v.Revision, pod.Metadata.UID, pod.Metadata.ResourceVersion})
		if id != "" && !r.Launch.owner(c, pod) {
			return v, errParkingUnavailable
		}
		if pod.Status.Phase != "Running" || !podStatus(pod).Ready || pod.Metadata.DeletionTimestamp != nil {
			if latest < r.Prior || r.Launch.PodUID != pod.Metadata.UID {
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
		if !r.Launch.pinned() || c.stale(pod, principal, name) != nil {
			return v, nil
		}
		if !r.reconcileJobs(ctx, c, pod) {
			return v, nil
		}
		if !r.Launch.matches(c, pod) || r.Launch.Principal != principal || r.Launch.Pool != v.Pool {
			return v, nil
		}
		inode, err := c.store.SessionInode(name, r.Launch.physical())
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
	if err != nil || r.Launch.verifyStorage(desired) != nil ||
		pod != nil && !r.Launch.writerLayout(c, pod, pool, desired) {
		return v, nil
	}
	pins, err := r.Launch.claims(ctx, c, desired, false)
	if err != nil || !c.live(ctx, name) {
		return v, nil
	}
	r.Launch.Claims = pins
	if v.State == "running" {
		// In particular bind the first observed volume of a delayed-binding PVC.
		v.Revision = revision([]any{v.Revision, pins})
		if len(r.Launch.Temporary) != 0 {
			v.temporary, ok = r.Launch.temporaryPins(ctx, c)
			if !ok || !c.live(ctx, name) {
				return v, nil
			}
			v.Revision = revision([]any{v.Revision, v.temporary})
		}
	}
	if v.State == "running" && len(r.Jobs) > 0 {
		if _, err := c.ownedJobs(ctx, r.Launch.physical(), r.Launch.PodUID, r.Jobs); err != nil {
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
	// Launch and warm claim acquire these locks in the same order. Freeze
	// optional mount selection across the final render, intent and API calls.
	current, n, err := c.parkingRecord(name)
	if err != nil || n == 0 || current.Launch.Principal != principal {
		return errParkingUnavailable
	}
	release, err := c.poolLocks.acquire(ctx, executionKey(principal, current.Launch.Pool))
	if err != nil {
		return err
	}
	defer release()
	v, err := l.observe(ctx, principal, name, "")
	if err != nil || !v.Matches(principal, name, "") || v.Revision != op.ExpectedRevision || op.ID == "" || slices.ContainsFunc(v.record.History, func(old parking.Operation) bool { return old.ID == op.ID }) {
		return errParkingUnavailable
	}
	if op.Action == "park" && v.CanPark {
		v.record.observeReady(c, v.pod)
	}
	v.record.History = append(v.record.History, op)
	if !parking.ValidHistory(v.record.History, op.Action == "park") {
		return errParkingUnavailable
	}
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
		if !v.sameWriter(ctx, c) {
			return errParkingUnavailable
		}
		// Keep the exact legacy cold Park representation. The stamp is a
		// running-writer check, outside the canonical cold restore shape.
		stamp := v.record.Launch.Stamp
		if v.record.Launch.Warm == nil {
			v.record.Launch.Stamp = ""
		}
		if err := commit("parking"); err != nil {
			return err
		}
		v.record.Launch.Stamp = stamp
		uid := v.pod.Metadata.UID
		if err := c.streams.stop(ctx, uid); err != nil {
			return err
		}
		jobs, err := c.ownedJobs(ctx, v.pod.Metadata.Name, uid, v.record.Jobs)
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
		if !v.sameWriter(ctx, c) {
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

// Read both forms of ownership again. A lost assignment or a second
// physical writer must not be hidden by a successful name-only GET.
func (v *parkingView) sameWriter(ctx context.Context, c *Controller) bool {
	r := v.record.Launch
	_, p, err := c.resolveInstance(ctx, r.Principal, r.Sandbox)
	pool, ok := c.pool(r.Principal, r.Pool)
	if err != nil || !ok || !r.writerLayout(c, p, pool, v.manifest) || p.Metadata.ResourceVersion != v.pod.Metadata.ResourceVersion ||
		p.Status.Phase != "Running" || !podStatus(p).Ready {
		return false
	}
	if pins, valid := r.temporaryPins(ctx, c); !valid || !maps.Equal(pins, v.temporary) {
		return false
	}
	inode, err := c.store.SessionInode(r.Sandbox, r.physical())
	return err == nil && inode == r.Session && c.live(ctx, r.Sandbox)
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
	if _, current, err := c.resolveInstance(ctx, r.Principal, name); err != nil || current != nil || !r.writerGone(ctx, c) {
		return errParkingUnavailable
	}
	if _, err := r.claims(ctx, c, v.manifest, false); err != nil {
		return err
	}
	if !r.temporaryGone(ctx, c) || !c.jobsGone(ctx, v.record.Jobs) || !c.live(ctx, name) {
		return errParkingUnavailable
	}
	digest := stamp(desired, r.Claims)
	created, err := c.client.CreateWorkspace(ctx, stampedPod(desired, digest))
	if err != nil || created == nil || created.Metadata.UID == r.PodUID || !c.live(ctx, name) {
		return errParkingUnavailable
	}
	r.PodUID, r.Stamp, r.Warm = created.Metadata.UID, digest, nil
	r.Temporary, err = temporaryNames(desired, name)
	if err != nil {
		return err
	}
	v.record.Jobs = nil
	pool, ok := c.pool(r.Principal, r.Pool)
	if !ok || !r.writerLayout(c, created, pool, desired) {
		return errParkingUnavailable
	}
	if _, err := r.claims(ctx, c, v.manifest, false); err != nil {
		return err
	}
	_, current, err := c.resolveInstance(ctx, r.Principal, name)
	if err != nil || !r.writerLayout(c, current, pool, desired) || !c.live(ctx, name) {
		return errParkingUnavailable
	}
	if err := c.store.RestoreSlot(name, r.Session); err != nil {
		return err
	}
	v.record.State = "running"
	v.record.observeReady(c, current)
	if err := commit("running"); err != nil {
		return err
	}
	c.touch(name, 0)
	return nil
}
