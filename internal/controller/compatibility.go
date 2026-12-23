package controller

import "github.com/lerenn/paseo-kubepools/internal/leadership"

func incompatibleAssignment() *Refusal {
	return &Refusal{Status: 409, Message: "Workspace release or pool configuration cannot be verified. Restore the matching configuration before retrying."}
}

// Check the physical writer independently of the logical restore manifest.
// Even when settings match, a different execution revision changes the Pod.
// In particular an omitted field need not hash like its explicit default.
func sameRevisions(a map[string]string, release, execution, settings string) bool {
	return a[instanceRevisionAnnotation] == release &&
		a[executionRevisionAnnotation] == execution &&
		a[settingsAnnotation] == settings
}

type assignmentUse int

const (
	useWriter assignmentUse = iota
	recoverLaunch
	discoverLaunch
)

// Called under the workspace lock. A compatible prior render is required even
// between retirement and the next ordinary launch. A Job-only journal cannot
// prove a launch or authorize parking. Legacy writers still carry revisions.
func (c *Controller) compatibleAssignment(principal, workspace string, p *leadership.WorkspacePod, launch coldLaunch, use assignmentUse) bool {
	if p != nil {
		if _, ok := c.pool(principal, p.Metadata.Annotations[poolAnnotation]); !ok ||
			!c.writers.owns(p, principal) || slotWorkspace(p) != workspace || c.stale(p, principal, workspace) != nil {
			return false
		}
	}
	if launch.PodUID == "" {
		return true
	}
	if launch.Principal != principal || launch.Sandbox != workspace ||
		p != nil && launch.Pool != p.Metadata.Annotations[poolAnnotation] {
		return false
	}
	if !launch.pinned() {
		return true
	}
	pool, ok := c.pool(principal, launch.Pool)
	if !ok {
		return false
	}
	desired, err := launch.assignmentRender(pool, c.mounts.effective(principal, launch.Pool, pool.optional))
	if err != nil {
		return false
	}
	if p == nil {
		return true
	}
	if p.Metadata.UID != launch.PodUID {
		// Discovery for PUT only. The previous receipt cannot authorize use
		// or retirement of a candidate, even if the Pod reports Ready.
		// Never send an unverified candidate through failure cleanup.
		return (use == recoverLaunch || use == discoverLaunch) && p.Metadata.DeletionTimestamp == nil && podFailure(p) == nil
	}
	if p.Metadata.DeletionTimestamp != nil {
		// A committed cold Park omits the running stamp by design.
		if launch.owner(c, p) {
			return true
		}
		// Kubernetes may still return the terminating pod after the writer
		// finalizer is released. Only the initial PUT lookup can report it
		// as deleting. Never authorize a writer or create a successor here.
		return use == discoverLaunch && launch.samePod(c, p) && p.SessionWriterStopped() && launch.unbound(c, p.Metadata.Name)
	}
	inode, err := c.store.SessionInode(workspace, launch.physical())
	return err == nil && inode == launch.Session && launch.writerLayout(c, p, pool, desired)
}

func (c *Controller) compatibleRunning(principal, workspace string, p *leadership.WorkspacePod) bool {
	return c.checkRunning(principal, workspace, p, useWriter)
}

func (c *Controller) checkRunning(principal, workspace string, p *leadership.WorkspacePod, use assignmentUse) bool {
	if c.replacements != nil {
		if held, err := c.replacements.handoffFor(workspace); err != nil || held != nil {
			return false
		}
	}
	var r parkingRecord
	if c.store != nil {
		var n int
		var err error
		r, n, err = c.parkingRecord(workspace)
		if err != nil || n != 0 && r.State != "running" {
			return false
		}
	}
	return c.compatibleAssignment(principal, workspace, p, r.Launch, use)
}
