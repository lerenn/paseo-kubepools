package controller

import (
	"context"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

func identityConflict() error {
	return &Refusal{Status: 409, Message: "Conflicting workspace ownership or storage. Reconcile ownership before retrying."}
}

// A previous writer must not disappear from inventory just because a
// selector or naming convention changed. Check once before taking leadership.
func (c *Controller) checkInstanceKeys(ctx context.Context) error {
	item, err := c.replacements.handoff()
	if err != nil {
		return err
	}
	if item != nil && (!workspaceid.Valid(item.Workspace) || !workspaceid.Valid(item.PodName)) {
		return identityConflict()
	}
	pods, err := c.client.ListWorkspacePods(ctx, instanceLabel+"="+c.writers.serviceName+","+managedLabel+" in ("+managedBy+",paseo-sandbox-controller)")
	if err != nil {
		return err
	}
	for _, pod := range pods {
		assignment, assigned := pod.Metadata.Labels[assignmentLabel]
		if pod.Metadata.Labels[managedLabel] != managedBy || !workspaceid.Valid(pod.Metadata.Name) || assigned && !workspaceid.Valid(assignment) {
			return identityConflict()
		}
	}
	return nil
}

// A warm Pod's physical name is independent of its assigned workspace.
// Resolve both forms of ownership under the assignment lock.
func (c *Controller) resolveInstance(ctx context.Context, principal, name string) (string, *leadership.WorkspacePod, error) {
	if !workspaceid.Valid(name) {
		return "", nil, identityConflict()
	}
	pod, err := c.client.GetWorkspace(ctx, name)
	if err != nil {
		return "", nil, err
	}
	if pod != nil && (pod.Metadata.Name != name || pod.Metadata.Labels[poolLabel] != "" || slotWorkspace(pod) != name) {
		return "", nil, identityConflict()
	}
	if c.warm != nil {
		assigned, err := c.warm.assigned(ctx, principal, name)
		if err != nil {
			return "", nil, err
		}
		if assigned != nil {
			if pod != nil || assigned.Metadata.Labels[poolLabel] == "" || !workspaceid.Valid(assigned.Metadata.Name) || slotWorkspace(assigned) != name {
				return "", nil, identityConflict()
			}
			pod = assigned
		}
	}
	if pod != nil && !c.writers.owns(pod, principal) {
		return "", nil, identityConflict()
	}
	if c.store != nil {
		if _, err := c.store.HasWorkspace(name); err != nil {
			return "", nil, err
		}
		bound, err := c.store.BoundPod(name)
		if err != nil {
			return "", nil, err
		}
		if bound != "" && pod != nil && bound != pod.Metadata.Name {
			return "", nil, identityConflict()
		}
	}
	if c.replacements != nil {
		if _, err := c.replacements.handoffFor(name); err != nil {
			return "", nil, err
		}
	}
	return name, pod, nil
}

func (c *Controller) find(ctx context.Context, principal, preferred string) (string, *leadership.WorkspacePod, error) {
	return c.findAssignment(ctx, principal, preferred, useWriter)
}

func (c *Controller) findAssignment(ctx context.Context, principal, preferred string, use assignmentUse) (string, *leadership.WorkspacePod, error) {
	name, pod, err := c.resolveInstance(ctx, principal, preferred)
	if err != nil {
		return "", nil, err
	}
	if c.parked(name) {
		return "", nil, &Refusal{Status: 409, Message: "Workspace is parked or changing state. Requeue it explicitly."}
	}
	if pod != nil {
		if _, ok := c.pool(principal, pod.Metadata.Annotations[poolAnnotation]); !ok {
			return "", nil, &Refusal{Status: 403, Message: "Pool access has been removed."}
		}
	}
	if !c.checkRunning(principal, name, pod, use) {
		return "", nil, incompatibleAssignment()
	}
	return name, pod, nil
}
