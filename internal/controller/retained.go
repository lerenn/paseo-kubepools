package controller

import (
	"context"
	"maps"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

// Rebuild the old render before trusting its pins, including an optional
// claim that will be detached. Keep any first binding for all further
// comparisons in this operation. A name alone never identifies a claim.
func (r *coldLaunch) retained(ctx context.Context, c *Controller) bool {
	pool, ok := c.pool(r.Principal, r.Pool)
	if !ok || !r.pinned() {
		return false
	}
	prior, err := r.assignmentRender(pool, c.mounts.effective(r.Principal, r.Pool, pool.optional))
	if err != nil {
		return false
	}
	pins, err := r.claims(ctx, c, prior, false)
	if err != nil {
		return false
	}
	r.Claims = pins
	return true
}

// retained replaces Claims only after verifying every prior pin. Make
// first bindings durable on the old receipt before relying on them across
// any external mutation. Keep the writer, operations, readiness and Jobs.
func (c *Controller) commitBindings(ctx context.Context, r parkingRecord, seq int, before map[string]claimPin) (int, error) {
	if maps.Equal(before, r.Launch.Claims) {
		return seq, nil
	}
	if !c.live(ctx, r.Launch.Sandbox) {
		return seq, errParkingUnavailable
	}
	if err := c.record(ctx, r.Launch.Sandbox, seq, r); err != nil {
		return seq, err
	}
	if !c.live(ctx, r.Launch.Sandbox) {
		return seq, errParkingUnavailable
	}
	return seq + 1, nil
}

func (r coldLaunch) unbound(c *Controller, pod string) bool {
	inode, err := c.store.SessionInode(r.Sandbox, "")
	return err == nil && inode == r.Session && inode != 0 && c.store.CheckRetirement(r.Sandbox, pod, inode) == nil
}

// Pool validation guarantees that optional PVCs are disjoint from all
// mandatory storage. Only those approved names may enter or leave the set.
func (r coldLaunch) accepts(pool controllerPool, next map[string]claimPin) bool {
	optional := map[string]bool{}
	for _, m := range pool.optional {
		optional[m.ClaimName] = true
	}
	for name, old := range r.Claims {
		pin, ok := next[name]
		if ok && pin != old || !ok && !optional[name] {
			return false
		}
	}
	for name, pin := range next {
		if _, ok := r.Claims[name]; ok {
			continue
		}
		if !optional[name] {
			return false
		}
		for _, old := range r.Claims {
			if pin.UID == old.UID || pin.Volume != "" && pin.Volume == old.Volume {
				return false
			}
		}
	}
	return true
}

// Check the final candidate, including the immutable CREATE stamp, before
// binding a retained session. A returned conflict or a recovered warm claim
// has to pass the same checks as a newly provisioned writer.
func (c *Controller) successor(ctx context.Context, call Request, p *leadership.WorkspacePod, prior *coldLaunch) (coldLaunch, error) {
	pool, ok := c.pool(call.Principal, call.Pool)
	if !ok || p.Metadata.UID == prior.PodUID || !prior.retained(ctx, c) {
		return coldLaunch{}, incompatibleAssignment()
	}
	next, err := c.launchEvidence(ctx, call, p, prior.Session)
	if err != nil || !prior.accepts(pool, next.Claims) || !c.live(ctx, prior.Sandbox) {
		return coldLaunch{}, incompatibleAssignment()
	}
	return next, nil
}

// A standby has no assignment until the conditional API call. Validate the
// exact projected claim locally without modifying the inventory object.
func (c *Controller) checkStandby(ctx context.Context, call Request, prior *coldLaunch, p leadership.WorkspacePod) error {
	if !prior.pinned() {
		return nil
	}
	p.Metadata.Labels = maps.Clone(p.Metadata.Labels)
	p.Metadata.Annotations = maps.Clone(p.Metadata.Annotations)
	p.Metadata.Labels[assignmentLabel] = prior.Sandbox
	maps.Copy(p.Metadata.Annotations, launchAnnotations(call.Identity))
	if _, err := c.successor(ctx, call, &p, prior); err != nil || !prior.unbound(c, p.Metadata.Name) {
		return incompatibleAssignment()
	}
	return nil
}
