package controller

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func (c *Controller) sweepOwned(ctx context.Context, pod *leadership.WorkspacePod, workspace string, stranded bool) error {
	principal := pod.Metadata.Labels[principalLabel]
	if stranded || pod.Metadata.DeletionTimestamp != nil || c.writers.busy(workspace) ||
		!c.compatibleRunning(principal, workspace, pod) {
		return nil
	}
	c.observeReadiness(pod)
	pool, _ := c.pool(principal, pod.Metadata.Annotations[poolAnnotation])
	activity := c.activityFor(workspace)
	if activity.last.IsZero() {
		activity = c.touch(workspace, 0)
	}
	idle := !c.disableIdleEviction && pool.idle > 0 && activity.active == 0 && time.Since(activity.last) >= pool.idle
	if !idle && podFailure(pod) == nil {
		return nil
	}

	// The list predates the lock. Resolve both names again before a
	// retirement and use the exact verified object for the delete.
	_, current, err := c.resolveInstance(ctx, principal, workspace)
	if err != nil {
		return err
	}
	if current == nil || current.Metadata.UID != pod.Metadata.UID || current.Metadata.DeletionTimestamp != nil ||
		!c.compatibleRunning(principal, workspace, current) {
		return nil
	}
	pod = current
	failure, replaced, err := c.retireDead(ctx, pod, workspace)
	if err != nil || replaced {
		return err
	}
	if idle {
		if err := c.recordReady(ctx, workspace, pod); err != nil {
			return err
		}
		err = c.client.DeleteWorkspace(ctx, pod, true)
		if err != nil && !errors.Is(err, leadership.ErrConflict) {
			c.transition(pod, "deletion", "failed", "idle-timeout")
			return err
		}
		if err == nil {
			c.reportPod(pod, "idle-timeout", "deleted")
		}
		c.activityMu.Lock()
		delete(c.activity, workspace)
		c.activityMu.Unlock()
		if failure != nil {
			c.crashes.clear(workspace)
		}
	}
	return nil
}

func (c *Controller) sweep(ctx context.Context) error {
	selector := strings.Join([]string{managedSelector, instanceLabel + "=" + c.writers.serviceName}, ",")
	pods, err := c.client.ListWorkspacePods(ctx, selector)
	if err != nil {
		return err
	}
	assignments := make(map[string]int, len(pods))
	for _, pod := range pods {
		assignments[slotWorkspace(&pod)]++
		if !c.writers.owns(&pod, pod.Metadata.Labels[principalLabel]) {
			continue
		}
		if slotWorkspace(&pod) == "" {
			c.observeReadiness(&pod)
		}
		c.reportStuck(&pod)
		if pod.Metadata.DeletionTimestamp != nil {
			c.transition(&pod, "termination", "started", "")
		}
	}
	workspaces := make(map[string]bool, len(pods))
	for _, pod := range pods {
		workspace := slotWorkspace(&pod)
		if workspace == "" {
			continue
		}
		workspaces[workspace] = true
		stranded := assignments[workspace] != 1
		release, err := c.locks.acquire(ctx, workspace)
		if err != nil {
			return err
		}
		err = c.sweepOwned(ctx, &pod, workspace, stranded)
		release()
		if err != nil {
			return err
		}
	}
	if err := c.drainReplacements(ctx); err != nil {
		return err
	}
	c.activityMu.Lock()
	for name, entry := range c.activity {
		if !workspaces[name] && entry.active == 0 {
			delete(c.activity, name)
		}
	}
	c.activityMu.Unlock()
	c.crashes.prune()
	c.pruneNotices(pods)
	return nil
}

func (c *Controller) withLeadership(ctx context.Context, task func(context.Context) error) (bool, error) {
	if c.leader == nil {
		return true, task(ctx)
	}
	release, ok := c.leader.EnterMutation(ctx)
	if !ok {
		return false, nil
	}
	defer release()
	return true, task(ctx)
}

func (c *Controller) runMaintenance(ctx context.Context, label string, interval time.Duration, task func(context.Context) error) {
	for {
		entered, err := c.withLeadership(ctx, task)
		if err != nil && ctx.Err() == nil {
			c.logError(errors.New(label + ": " + err.Error()))
		}
		wait := interval
		if !entered {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Controller) startMaintenance(ctx context.Context) {
	go c.runMaintenance(ctx, "workspace sweep", time.Minute, c.sweep)
	poolInterval := time.Minute
	for _, pool := range c.pools {
		if pool.warmCount > 0 {
			poolInterval = time.Second
			break
		}
	}
	go c.runMaintenance(ctx, "warm pool reconciliation", poolInterval, c.warm.tick)
	go c.runMaintenance(ctx, "session storage retirement", time.Second, func(ctx context.Context) error {
		return c.writers.retireWriters(ctx, func() error { return c.drainReplacements(ctx) })
	})
}
