package controller

import (
	"context"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

func identityConflict() error {
	return &Refusal{Status: 409, Message: "Conflicting workspace ownership or storage. Reconcile both instance names before retrying."}
}

// resolveInstance runs under the common workspace lock. A physical warm pod's
// name is independent of the assignment key used for locks, state and sessions.
// No spelling can win over evidence of a second writer.
func (c *Controller) resolveInstance(ctx context.Context, principal, preferred string) (string, *leadership.WorkspacePod, error) {
	current, old := workspaceid.Pair(preferred)
	var key string
	var pod *leadership.WorkspacePod
	for _, name := range []string{current, old} {
		candidate, err := c.client.GetWorkspace(ctx, name)
		if err != nil {
			return "", nil, err
		}
		if candidate != nil && (candidate.Metadata.Name != name || candidate.Metadata.Labels[poolLabel] != "" || slotWorkspace(candidate) != name) {
			return "", nil, identityConflict()
		}
		if c.warm != nil {
			assigned, err := c.warm.assigned(ctx, principal, name)
			if err != nil {
				return "", nil, err
			}
			if assigned != nil {
				if candidate != nil || assigned.Metadata.Labels[poolLabel] == "" || !workspaceid.Valid(assigned.Metadata.Name) || slotWorkspace(assigned) != name {
					return "", nil, identityConflict()
				}
				candidate = assigned
			}
		}
		if candidate != nil && !c.writers.owns(candidate, principal) {
			return "", nil, identityConflict()
		}
		exists := candidate != nil
		if c.store != nil {
			persisted, err := c.store.HasWorkspace(name)
			if err != nil {
				return "", nil, err
			}
			bound, err := c.store.BoundPod(name)
			if err != nil {
				return "", nil, err
			}
			if bound != "" && candidate != nil && bound != candidate.Metadata.Name {
				return "", nil, identityConflict()
			}
			exists = exists || persisted || bound != ""
		}
		if c.replacements != nil {
			item, err := c.replacements.handoffFor(name)
			if err != nil {
				return "", nil, err
			}
			exists = exists || item != nil || c.replacements.has(name)
		}
		if exists {
			if key != "" {
				return "", nil, identityConflict()
			}
			key, pod = name, candidate
		}
	}
	if key == "" {
		key = preferred
	}
	return key, pod, nil
}

func (c *Controller) find(ctx context.Context, principal, preferred string) (string, *leadership.WorkspacePod, error) {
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
	return name, pod, nil
}
