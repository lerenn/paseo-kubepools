package controller

import (
	"context"
	"encoding/json"
	"maps"
	"strings"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

const launchStamp = "paseo.dev/parking-launch"

// Commit to the actual render submitted at CREATE, before a standby has an
// assignment. Do not put requests, credentials or claim details on the Pod.
// A WaitForFirstConsumer claim has a UID before it has a volume. The private
// journal pins the binding independently and Park requires it to be Bound.
func stamp(m podManifest, pins map[string]claimPin) string {
	uids := make(map[string]string, len(pins))
	for name, pin := range pins {
		uids[name] = pin.UID
	}
	return revision([]any{m.object, uids})
}

func (c *Controller) stampLaunch(ctx context.Context, m podManifest) any {
	_, ok := m.object.(podspec.Pod)
	if !ok {
		return m.object
	}
	pins, err := (coldLaunch{}).claims(ctx, c, m, true)
	if err != nil || len(pins) == 0 {
		// Lack of evidence holds parking only. Never fabricate it on a later GET.
		return m.object
	}
	return stampedPod(m, stamp(m, pins))
}

func stampedPod(m podManifest, digest string) podspec.Pod {
	pod := m.object.(podspec.Pod)
	pod.Metadata.Annotations = maps.Clone(m.annotations)
	pod.Metadata.Annotations[launchStamp] = digest
	return pod
}

// Persist only validated layout inputs. The launch PUT describes the claimed
// checkout. A linked reservation has already moved to worktrees/<admin> there.
func launchRequest(body map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	var root string
	git, err := podspec.ParseGitLayout(body["git"], body["gitDir"])
	if err != nil || git.Parked || json.Unmarshal(body["root"], &root) != nil || root == "" {
		return nil, errParkingUnavailable
	}
	out := map[string]json.RawMessage{"root": wireJSON(root), "git": wireJSON(git)}
	if git.Layout == "linked" {
		var path string
		if json.Unmarshal(body["gitDir"], &path) != nil {
			return nil, errParkingUnavailable
		}
		out["gitDir"] = wireJSON(path)
	}
	names, err := podspec.ParseSSHFiles(body["ssh"])
	if err != nil {
		return nil, err
	}
	if len(names) != 0 {
		out["ssh"] = wireJSON(names)
	}
	return out, nil
}

// The Workspace PUT has already passed Gateway authentication, target binding,
// pool checks, assignment resolution and session activation under the slot lock.
// A verified retry can finish a missing receipt but can never re-pin this UID.
func (c *Controller) pinLaunch(ctx context.Context, call Request, p *leadership.WorkspacePod, record parkingRecord, seq int) error {
	name := c.workspaceName(call)
	if seq != 0 {
		old := record.Launch
		if record.State != "running" || old.Principal != call.Principal || old.Pool != call.Pool {
			return errParkingUnavailable
		}
		if old.PodUID == p.Metadata.UID && old.pinned() {
			if record.observeReady(c, p) {
				return c.record(ctx, name, seq, record)
			}
			return nil
		}
	}
	inode, err := c.store.SessionInode(name, p.Metadata.Name)
	if err != nil || record.Launch.Session != 0 && record.Launch.Session != inode {
		if record.Launch.pinned() {
			return incompatibleAssignment()
		}
		return nil
	}
	var r coldLaunch
	if record.Launch.pinned() {
		r, err = c.successor(ctx, call, p, &record.Launch)
		if err != nil {
			return err
		}
	} else {
		r, err = c.launchEvidence(ctx, call, p, inode)
		if err != nil {
			return nil
		}
	}
	// On a verified new launch drop only proven-gone prior Jobs. Failed
	// reconciliation leaves every unresolved pin intact, including a lost
	// create response. No passive read can append a journal entry.
	record.reconcileJobs(ctx, c, p)
	if current, err := c.store.SessionInode(name, r.physical()); err != nil || current != r.Session {
		return incompatibleAssignment()
	}
	record.Launch, record.State, record.Prior = r, "running", len(record.History)
	return c.record(ctx, name, seq, record)
}

func (c *Controller) launchEvidence(ctx context.Context, call Request, p *leadership.WorkspacePod, inode uint64) (coldLaunch, error) {
	name := c.workspaceName(call)
	r := coldLaunch{
		Principal: call.Principal, Sandbox: name, Pool: call.Pool,
		ServiceUID: c.writers.serviceUID, PodUID: p.Metadata.UID,
		Labels: launchAnnotations(podIdentity(p)), Stamp: p.Metadata.Annotations[launchStamp],
	}
	if p.Metadata.Name != name {
		r.Warm = &warmSource{Pod: p.Metadata.Name, Reservation: p.Metadata.Labels[reservationLabel]}
	}
	pool, ok := c.pool(r.Principal, r.Pool)
	if !ok || !tokenHash.MatchString(r.Stamp) || !r.matches(c, p) || c.stale(p, r.Principal, name) != nil {
		return coldLaunch{}, errParkingUnavailable
	}
	if key := call.Identity.WorkspaceKey; key != "" && key != r.Labels[workspaceKeyAnnotation] {
		return coldLaunch{}, errParkingUnavailable
	}
	var err error
	r.Request, err = launchRequest(call.Body)
	if err != nil {
		return coldLaunch{}, errParkingUnavailable
	}
	r.Session = inode
	selected := c.mounts.effective(r.Principal, r.Pool, pool.optional)
	if saved := approvals(pool, selected); len(saved) > 0 {
		r.Request[approvalKey] = wireJSON(saved)
	}
	desired, shape, err := r.renderSelected(pool, selected)
	if err != nil {
		return coldLaunch{}, errParkingUnavailable
	}
	r.Shape = shape
	r.Claims, err = r.claims(ctx, c, desired, true)
	if err != nil || !r.pinned() {
		return coldLaunch{}, errParkingUnavailable
	}
	r.Temporary, err = temporaryNames(desired, r.physical())
	if err != nil {
		return coldLaunch{}, errParkingUnavailable
	}
	if !r.writerLayout(c, p, pool, desired) {
		return coldLaunch{}, errParkingUnavailable
	}
	return r, nil
}

// Rebuild the physical writer independently of the canonical resume manifest.
// Only a claimed standby can use the reserved Git admin and physical slot.
// The pre-assignment digest covers the original pool revision and reservation.
// Neither current inventory nor the presence of a Job proves a launch.
func (r coldLaunch) writerLayout(c *Controller, p *leadership.WorkspacePod, pool controllerPool, desired podManifest) bool {
	if !r.matches(c, p) || !maps.Equal(r.Labels, launchAnnotations(podIdentity(p))) ||
		r.Stamp != p.Metadata.Annotations[launchStamp] {
		return false
	}
	if _, present := p.Metadata.Annotations[launchStamp]; present != (r.Stamp != "") {
		return false
	}
	if r.Warm == nil {
		// Older completed Resume journals already pin the full cold render.
		return (r.Stamp == "" || r.Stamp == stamp(desired, r.Claims)) && r.layout(c, p, desired)
	}
	request := maps.Clone(r.Request)
	git, err := podspec.ParseGitLayout(request["git"], request["gitDir"])
	if err != nil || git.Parked {
		return false
	}
	switch git.Layout {
	case "linked":
		if git.Admin != r.Warm.Reservation {
			return false
		}
		git.Parked = true
		request["git"] = wireJSON(git)
	case "none":
	default:
		return false
	}
	active, err := pool.build(r.physical(), r.Principal, request, desired.selected)
	if err != nil {
		return false
	}
	active.labels[poolLabel], active.labels[reservationLabel] = r.Pool, r.Warm.Reservation
	for _, key := range []string{poolRevision, "paseo.dev/rev-profile", "paseo.dev/rev-credentials", "paseo.dev/rev-mounts", "paseo.dev/rev-shape"} {
		value := p.Metadata.Annotations[key]
		if value == "" {
			return false
		}
		active.annotations[key] = value
	}
	if stamp(active, r.Claims) != r.Stamp {
		return false
	}
	maps.Copy(active.annotations, r.Labels)
	return r.layout(c, p, active) && r.verifyStorage(active) == nil
}

// The original physical name must be vacant as well as the logical slot.
// A missing selector result alone cannot establish warm Pod retirement.
func (r coldLaunch) writerGone(ctx context.Context, c *Controller) bool {
	if r.Warm == nil {
		return true
	}
	p, err := c.client.GetWorkspace(ctx, r.physical())
	return err == nil && p == nil
}

// Never retire a writer if the controller cannot observe temporary claim
// deletion. In particular a named-PVC-only Role cannot infer this from RBAC.
func (r coldLaunch) temporaryPins(ctx context.Context, c *Controller) (map[string]claimPin, bool) {
	if !r.destinationFree(ctx, c) {
		return nil, false
	}
	pins := make(map[string]claimPin, len(r.Temporary))
	for _, name := range r.Temporary {
		claim, err := c.client.GetVolumeClaim(ctx, name)
		if err != nil || claim == nil || claim.Metadata.Name != name || claim.Metadata.UID == "" ||
			claim.Metadata.DeletionTimestamp != nil || len(claim.Metadata.Owners) != 1 ||
			claim.Status.Phase != "Bound" || claim.Spec.VolumeName == "" {
			return nil, false
		}
		o := claim.Metadata.Owners[0]
		if o.APIVersion != "v1" || o.Kind != "Pod" || o.Name != r.physical() || o.UID != r.PodUID || !o.Controller {
			return nil, false
		}
		pin := claimPin{claim.Metadata.UID, claim.Spec.VolumeName}
		for _, set := range []map[string]claimPin{r.Claims, pins} {
			for _, other := range set {
				if pin.UID == other.UID || pin.Volume == other.Volume {
					return nil, false
				}
			}
		}
		pins[name] = pin
	}
	return pins, true
}

// A warm Pod and the restored Pod have different Kubernetes-generated
// ephemeral claim names. Verify both before the first irreversible step.
func (r coldLaunch) destinationFree(ctx context.Context, c *Controller) bool {
	if r.Warm == nil {
		return true
	}
	for _, name := range r.Temporary {
		suffix, ok := strings.CutPrefix(name, r.physical()+"-")
		if !ok || suffix == "" {
			return false
		}
		other, err := c.client.GetVolumeClaim(ctx, r.Sandbox+"-"+suffix)
		if err != nil || other != nil {
			return false
		}
	}
	return true
}
