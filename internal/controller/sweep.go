package controller

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
)

func (c *Controller) sweepOwned(ctx context.Context, pod *leadership.SandboxPod, workspace string, stranded bool) error {
	if c.parked(workspace) {
		return nil
	}
	principal := pod.Metadata.Labels[principalLabel]
	if !c.writers.owns(pod, principal) || pod.Metadata.DeletionTimestamp != nil {
		return nil
	}
	if c.writers.busy(workspace) {
		if !stranded && c.releaseRevision != "" {
			if item := c.stale(pod, principal, workspace); item != nil {
				c.replacements.enqueue(*item)
			}
		}
		return nil
	}
	if stranded {
		err := c.client.DeleteSandbox(ctx, pod, false)
		if errors.Is(err, leadership.ErrConflict) {
			return nil
		}
		if err == nil {
			c.reportPod(pod, "stranded-claim", "deleted")
		} else {
			c.transition(pod, "deletion", "failed", "stranded-claim")
		}
		return err
	}
	if failure := podFailure(pod); failure != nil {
		current, err := c.client.GetSandbox(ctx, pod.Metadata.Name)
		if err != nil {
			return err
		}
		if current == nil || current.Metadata.UID != pod.Metadata.UID || current.Metadata.DeletionTimestamp != nil {
			return nil
		}
		pod = current
	}
	failure, replaced, err := c.retireDead(ctx, pod, workspace)
	if err != nil {
		return err
	}
	if replaced {
		c.replacements.remove(workspace)
		return nil
	}
	var item *replacementItem
	if c.releaseRevision != "" && failure == nil {
		item = c.stale(pod, principal, workspace)
	}
	if item != nil {
		c.replacements.enqueue(*item)
	} else {
		c.replacements.remove(workspace)
	}
	activity := c.activityFor(workspace)
	if activity.last.IsZero() {
		activity = c.touch(workspace, 0)
	}
	profile, exists := c.profile(principal, pod.Metadata.Annotations[profileAnnotation])
	idle := 120 * time.Minute
	if exists {
		idle = profile.idle
	}
	if item == nil && idle > 0 && activity.active == 0 && time.Since(activity.last) >= idle {
		err := c.client.DeleteSandbox(ctx, pod, false)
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
	selector := strings.Join([]string{managedLabel + "=" + managedBy, instanceLabel + "=" + c.writers.serviceName}, ",")
	pods, err := c.client.ListSandboxPods(ctx, selector)
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(pods))
	for _, pod := range pods {
		names[pod.Metadata.Name] = true
		if !c.writers.owns(&pod, pod.Metadata.Labels[principalLabel]) {
			continue
		}
		c.observeReadiness(&pod)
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
		stranded := pod.Metadata.Labels[poolLabel] != "" && pod.Metadata.Name != workspace && names[workspace]
		if !stranded {
			workspaces[workspace] = true
		}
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
	if c.dockerState.fleet {
		go c.runMaintenance(ctx, "Docker state teardown", time.Second, c.reconcileDockerState)
	}

	go c.runMaintenance(ctx, "sandbox sweep", time.Minute, c.sweep)
	poolInterval := time.Minute
	for _, profile := range c.profiles {
		if profile.warmCount > 0 {
			poolInterval = time.Second
			break
		}
	}
	go c.runMaintenance(ctx, "warm pool reconciliation", poolInterval, c.warm.tick)
	go c.runMaintenance(ctx, "session storage retirement", time.Second, func(ctx context.Context) error {
		return c.writers.retireWriters(ctx, func() error { return c.drainReplacements(ctx) })
	})
}
