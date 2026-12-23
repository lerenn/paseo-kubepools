package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/httpstream"

	"github.com/lerenn/paseo-kubepools/internal/execstream"
	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

const (
	poolAnnotation              = "paseo.dev/profile"
	settingsAnnotation          = "paseo.dev/settings-revision"
	executionRevisionAnnotation = "paseo.dev/profile-revision"
	instanceRevisionAnnotation  = "paseo.dev/sandbox-pod-revision"
	gitAdminAnnotation          = "paseo.dev/git-admin"
	gitLayoutAnnotation         = "paseo.dev/git-layout"
	sshAnnotation               = "paseo.dev/ssh-files"
	submodulesAnnotation        = "paseo.dev/git-submodules"
	worktreeAnnotation          = "paseo.dev/worktree"
	repositoryAnnotation        = "paseo.dev/repository"
)

type controllerPool struct {
	protectedEnv                        []string
	info, requiredMounts                any
	idle                                time.Duration
	docker                              bool
	warmCount                           int
	dynamicWarm                         bool
	settingsRevision, executionRevision string
	mappings                            []sessionstorage.Mapping
	optional                            []approvedMount
	build                               func(name, principal string, request map[string]json.RawMessage, optional []mountMapping) (podManifest, error)
}

type podManifest struct {
	object              any
	selected            []mountMapping
	name                string
	labels, annotations map[string]string
}

type streamLeader interface {
	Leader
	WorkspaceDraining(string) bool
	ExecStarted(string) func()
}

type activityEntry struct {
	active int
	last   time.Time
}

type workspaceClient interface {
	GetVolumeClaim(context.Context, string) (*leadership.VolumeClaim, error)
	OpenPortForward(context.Context, string) (httpstream.Connection, error)
	GetWorkspace(context.Context, string) (*leadership.WorkspacePod, error)
	ListWorkspacePods(context.Context, string) ([]leadership.WorkspacePod, error)
	CreateWorkspace(context.Context, any) (*leadership.WorkspacePod, error)
	DeleteWorkspace(context.Context, *leadership.WorkspacePod, bool) error
	CreateEvent(context.Context, *leadership.WorkspacePod, string, string, string, string) error
}

type Controller struct {
	deployment           string
	keys                 map[string]string
	jobs                 jobClient
	streams              workloadStreams
	disableIdleEviction  bool
	client               workspaceClient
	store                *sessionstorage.Store
	leader               streamLeader
	writers              writerManager
	opener               execstream.Opener
	principals           map[string]Principal
	pools                map[string]controllerPool
	mounts               mountSelections
	locks, poolLocks     workspaceLocks
	crashes              *crashTracker
	replacements         *replacementQueue
	notices              notices
	releaseRevision      string
	warmPreviousRevision string
	activityMu           sync.Mutex
	activity             map[string]activityEntry
	warm                 *warmPool
	logError             func(error)
}

func (c *Controller) pool(principal, name string) (controllerPool, bool) {
	pool, exists := c.pools[name]
	return pool, exists && slices.Contains(c.principals[principal].Pools, name)
}

func (c *Controller) workspaceName(call Request) string {
	name := instanceName(c.writers.serviceName, call.Principal, call.Workspace)
	if prior, ok := c.keys[name]; ok {
		name = prior
	}
	return name
}

func (c *Controller) Pools(_ context.Context, call Request) (any, error) {
	pools := make([]any, 0, len(c.principals[call.Principal].Pools))
	for _, name := range c.principals[call.Principal].Pools {
		pools = append(pools, c.pools[name].info)
	}
	return map[string]any{"profiles": pools}, nil
}

func (c *Controller) Mounts(_ context.Context, call Request) (any, error) {
	pool, ok := c.pool(call.Principal, call.Pool)
	if !ok {
		return nil, &Refusal{Status: 403, Message: "Pool is unavailable for this credential."}
	}
	return map[string]any{
		"required": pool.requiredMounts,
		"optional": c.mounts.available(call.Principal, call.Pool, pool.optional),
		"editable": c.mounts.name != "" && slices.Contains(c.principals[call.Principal].MountEditors, call.Pool),
		"warm":     pool.warmCount > 0,
	}, nil
}

func (c *Controller) SetMounts(ctx context.Context, call Request) (any, error) {
	pool, ok := c.pool(call.Principal, call.Pool)
	if !ok {
		return nil, &Refusal{Status: 403, Message: "Pool is unavailable for this credential."}
	}
	release, err := c.poolLocks.acquire(ctx, executionKey(call.Principal, call.Pool))
	if err != nil {
		return nil, err
	}
	defer release()
	if err := c.mounts.set(ctx, call, pool.optional, slices.Contains(c.principals[call.Principal].MountEditors, call.Pool), func(next []mountMapping) error {
		return c.checkMountEdit(call, pool, next)
	}); err != nil {
		return nil, err
	}
	return c.Mounts(ctx, call)
}

func (c *Controller) PublishPool(ctx context.Context, call Request) (any, error) {
	pool, ok := c.pool(call.Principal, call.Pool)
	if !ok || pool.warmCount <= 0 {
		return nil, &Refusal{Status: 403, Message: "Warm pool is unavailable for this credential."}
	}
	return c.warm.publish(ctx, call, pool)
}

func rolloutRefusal() error {
	return &Refusal{Status: 503, Message: "This workspace is still running a command on the previous controller. Retry shortly.", Retry: true}
}

func (c *Controller) acquire(ctx context.Context, workspace string) (func(), error) {
	release, err := c.lockWorkspace(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if c.parked(workspace) {
		release()
		return nil, &Refusal{Status: 409, Message: "Workspace is parked or changing state. Requeue it explicitly."}
	}
	return release, nil
}

func (c *Controller) lockWorkspace(ctx context.Context, workspace string) (func(), error) {
	if c.writers.busy(workspace) {
		return nil, rolloutRefusal()
	}
	release, err := c.locks.acquire(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if c.writers.busy(workspace) {
		release()
		return nil, rolloutRefusal()
	}
	return release, nil
}

type instanceStatus struct {
	Pool                    *string   `json:"profile,omitempty"`
	PodUID                  string    `json:"podUid,omitempty"`
	Phase                   string    `json:"phase"`
	Ready                   bool      `json:"ready"`
	Deleting                bool      `json:"deleting"`
	GitLayout               *string   `json:"gitLayout,omitempty"`
	GitSubmodules           *[]string `json:"gitSubmodules,omitempty"`
	StuckTerminatingSeconds *int      `json:"stuckTerminatingSeconds,omitempty"`
}

func podStatus(pod *leadership.WorkspacePod) *instanceStatus {
	if pod == nil {
		return nil
	}
	result := &instanceStatus{PodUID: podIdentity(pod).PodUID, Phase: pod.Status.Phase, Deleting: pod.Metadata.DeletionTimestamp != nil}
	if result.Phase == "" {
		result.Phase = "Pending"
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			result.Ready = true
			break
		}
	}
	annotations := pod.Metadata.Annotations
	if value, ok := annotations[poolAnnotation]; ok {
		result.Pool = &value
	}
	if value, ok := annotations[gitLayoutAnnotation]; ok {
		result.GitLayout = &value
	}
	if value, ok := annotations[submodulesAnnotation]; ok {
		paths := []string{}
		for _, entry := range strings.Split(value, ",") {
			if before, _, ok := strings.Cut(entry, ":"); ok {
				paths = append(paths, before)
			}
		}
		result.GitSubmodules = &paths
	}
	result.StuckTerminatingSeconds = stuckTerminatingSeconds(pod, time.Now())
	return result
}

func (c *Controller) touch(workspace string, delta int) activityEntry {
	c.activityMu.Lock()
	defer c.activityMu.Unlock()
	entry := c.activity[workspace]
	entry.active += delta
	entry.last = time.Now()
	c.activity[workspace] = entry
	return entry
}

func (c *Controller) activityFor(workspace string) activityEntry {
	c.activityMu.Lock()
	defer c.activityMu.Unlock()
	return c.activity[workspace]
}

func (c *Controller) retireDead(ctx context.Context, pod *leadership.WorkspacePod, workspace string) (*Failure, bool, error) {
	failure := podFailure(pod)
	if failure == nil {
		return nil, false, nil
	}
	if !c.crashes.died(workspace, pod.Metadata.UID, *failure) {
		c.reportFailure(pod, failure)
		return failure, false, nil
	}
	err := c.client.DeleteWorkspace(ctx, pod, true)
	if err == nil {
		c.reportFailure(pod, failure)
		c.reportPod(pod, "pod-failed", "deleted")
	} else if errors.Is(err, leadership.ErrConflict) {
		err = nil
	} else {
		c.transition(pod, "deletion", "failed", "pod-failed")
	}
	return failure, true, err
}

func (c *Controller) stale(pod *leadership.WorkspacePod, principal, workspace string) *replacementItem {
	pool, ok := c.pool(principal, pod.Metadata.Annotations[poolAnnotation])
	if !ok {
		return nil
	}
	a := pod.Metadata.Annotations
	reason := ""
	switch {
	case a[instanceRevisionAnnotation] != c.releaseRevision:
		reason = "SandboxUpdated"
	case !sameRevisions(a, c.releaseRevision, pool.executionRevision, pool.settingsRevision):
		reason = "ProfileChanged"
	}
	if reason == "" {
		return nil
	}
	return &replacementItem{Workspace: workspace, Principal: principal, PodName: pod.Metadata.Name, PodUID: pod.Metadata.UID, Reason: reason, Identity: podIdentity(pod)}
}

// A replacement request contains a source UID and a reason, not the
// intended target render. Never replay a delete from such a request.
// Only settle a durable intent after positively identifying the retired
// writer, its unchanged configuration and its unbound session.
func (c *Controller) advanceReplacement(ctx context.Context, item replacementItem, started bool) (replacementResult, error) {
	hold := replacementResult{retry: !started, pending: started}
	if c.store == nil || c.writers.busy(item.Workspace) || c.parked(item.Workspace) {
		return hold, nil
	}
	_, current, err := c.resolveInstance(ctx, item.Principal, item.Workspace)
	if err != nil {
		return hold, err
	}
	r, n, err := c.parkingRecord(item.Workspace)
	if err != nil || !c.compatibleAssignment(item.Principal, item.Workspace, current, r.Launch, useWriter) {
		return hold, err
	}
	if !started {
		// A compatible writer needs no replacement. An absent writer
		// without a matching launch receipt is still unverified.
		if current == nil && (!r.Launch.pinned() || r.Launch.PodUID != item.PodUID || r.Launch.physical() != item.PodName) {
			return hold, nil
		}
		return replacementResult{}, nil
	}
	if current != nil || n == 0 || !r.Launch.pinned() || r.Launch.physical() != item.PodName ||
		r.Launch.PodUID != item.PodUID || !r.Launch.writerGone(ctx, c) ||
		!c.jobsGone(ctx, r.Jobs) || !r.Launch.temporaryGone(ctx, c) {
		return hold, nil
	}
	retired, err := handoffComplete(item, current, c.store.BoundPod)
	if err != nil || !retired {
		return hold, err
	}
	oldPins := r.Launch.Claims
	if !r.Launch.retained(ctx, c) || !r.Launch.unbound(c, item.PodName) || !c.live(ctx, item.Workspace) {
		return hold, nil
	}
	if _, err := c.commitBindings(ctx, r, n, oldPins); err != nil {
		return hold, err
	}
	c.crashes.replacing(item.Workspace, item.PodUID, Failure{Reason: item.Reason})
	controllerEvent(item.Identity, "replacement", "retired", "")
	return replacementResult{}, nil
}

func (c *Controller) drainReplacements(ctx context.Context) error {
	// Visit each held in-memory request at most once per pass. A durable
	// intent retains its existing priority over the entire queue.
	held := make(map[string]bool)
	for {
		state, result, err := c.replacements.run("", func(item replacementItem) bool {
			return !held[item.Workspace] && !c.writers.busy(item.Workspace) && c.activityFor(item.Workspace).active == 0
		}, func(item replacementItem, started bool, _ func() error) (replacementResult, error) {
			release, err := c.locks.acquire(ctx, item.Workspace)
			if err != nil {
				return replacementResult{}, err
			}
			defer release()
			result, err := c.advanceReplacement(ctx, item, started)
			if result.retry {
				held[item.Workspace] = true
			}
			return result, err
		})
		if err != nil || state != replacementProcessed || result.pending {
			return err
		}
	}
}

func (c *Controller) Status(ctx context.Context, call Request) (any, error) {
	name := c.workspaceName(call)
	release, err := c.lockWorkspace(ctx, name)
	if err != nil {
		return nil, err
	}
	defer release()
	if c.parked(name) {
		return nil, &Refusal{Status: 409, Message: "The workspace is parked or changing state."}
	}
	name, pod, err := c.find(ctx, call.Principal, name)
	if err != nil {
		return nil, err
	}
	if pod != nil {
		_, replaced, err := c.retireDead(ctx, pod, name)
		if err != nil {
			return nil, err
		}
		if replaced {
			pod, err = c.client.GetWorkspace(ctx, pod.Metadata.Name)
			if err != nil {
				return nil, err
			}
			if pod != nil && !c.compatibleRunning(call.Principal, name, pod) {
				return nil, incompatibleAssignment()
			}
		}
	}
	c.observeReadiness(pod)
	body := map[string]any{"sandbox": podStatus(pod)}
	if failure := c.crashes.last(name); failure != nil {
		body["lastFailure"] = failure
	}
	return body, nil
}

func (c *Controller) Stop(ctx context.Context, call Request) (any, error) {
	name := c.workspaceName(call)
	release, err := c.acquire(ctx, name)
	if err != nil {
		return nil, err
	}
	defer release()
	name, pod, err := c.find(ctx, call.Principal, name)
	if err != nil {
		return nil, err
	}
	if pod != nil {
		if err := c.recordReady(ctx, name, pod); err != nil {
			return nil, err
		}
		if err := c.client.DeleteWorkspace(ctx, pod, true); err != nil {
			c.transition(pod, "deletion", "failed", "deleted-by-request")
			return nil, err
		}
		if pod.Metadata.DeletionTimestamp == nil {
			c.reportPod(pod, "deleted-by-request", "deleted")
		}
	}
	c.crashes.clear(name)
	return map[string]any{"sandbox": nil}, nil
}

func sameGitAdmin(first, second string) bool {
	normalize := func(value string) string {
		if suffix, ok := strings.CutPrefix(value, "paseo-sandbox-reserved/"); ok {
			return "worktrees/" + suffix
		}
		return value
	}
	return normalize(first) == normalize(second)
}

func (c *Controller) matches(pod *leadership.WorkspacePod, principal string, desired podManifest) bool {
	if !c.writers.owns(pod, principal) {
		return false
	}
	for key, value := range desired.annotations {
		got, exists := pod.Metadata.Annotations[key]
		switch key {
		case executionRevisionAnnotation, settingsAnnotation, instanceRevisionAnnotation, sshAnnotation, submodulesAnnotation, workspaceKeyAnnotation, launchIDAnnotation:
			continue
		case gitAdminAnnotation:
			if exists && sameGitAdmin(got, value) {
				continue
			}
		default:
			if exists && got == value {
				continue
			}
		}
		return false
	}
	return true
}

func (c *Controller) createWithSlot(ctx context.Context, manifest podManifest) (*leadership.WorkspacePod, error) {
	return c.createInSlot(ctx, manifest, c.stampLaunch(ctx, manifest))
}

func (c *Controller) createInSlot(ctx context.Context, manifest podManifest, object any) (*leadership.WorkspacePod, error) {
	defer c.store.Created(manifest.name)
	if err := c.store.PrepareSlot(manifest.name); err != nil {
		return nil, err
	}
	created, err := c.client.CreateWorkspace(ctx, object)
	var rejected *leadership.APIError
	if errors.As(err, &rejected) && slices.Contains([]int{400, 403, 422}, rejected.Status) {
		if cleanupErr := c.store.Retire(manifest.name, ""); cleanupErr != nil {
			return nil, errors.Join(err, cleanupErr)
		}
	}
	return created, err
}

func (c *Controller) Launch(ctx context.Context, call Request) (any, error) {
	name := c.workspaceName(call)
	pool, ok := c.pool(call.Principal, call.Pool)
	if !ok {
		return nil, &Refusal{Status: 403, Message: "Pool is unavailable for this credential."}
	}
	if raw, exists := call.Body["privileged"]; exists {
		var expected *bool
		if json.Unmarshal(raw, &expected) != nil || expected == nil || *expected != pool.docker {
			return nil, &Refusal{Status: 409, Message: "Pool privilege changed. Select the pool again in Paseo."}
		}
	}
	var credential string
	if raw, exists := call.Body["credentialRevision"]; exists {
		if json.Unmarshal(raw, &credential) != nil || !tokenHash.MatchString(credential) {
			return nil, &Refusal{Status: 400, Message: "Invalid provider revision."}
		}
	}
	release, err := c.acquire(ctx, name)
	if err != nil {
		return nil, err
	}
	defer release()
	name, pod, err := c.findAssignment(ctx, call.Principal, name, discoverLaunch)
	if err != nil {
		return nil, err
	}
	desired, err := pool.build(name, call.Principal, call.Body, nil)
	if err != nil {
		message := "Invalid shared-worktree request. Check the pool's volume paths."
		if strings.Contains(err.Error(), "Git layout") || strings.Contains(err.Error(), "submodule repositories") {
			message = err.Error()
		}
		return nil, &Refusal{Status: 400, Message: message}
	}
	failure, replaced, err := c.retireDead(ctx, pod, name)
	if err != nil {
		return nil, err
	}
	if failure != nil {
		if !replaced {
			return nil, &Refusal{Status: 409, Message: c.crashes.loopMessage(name, ""), Extra: map[string]any{"failure": failure}}
		}
		c.crashes.told(name)
		status := podStatus(pod)
		status.Deleting = true
		return map[string]any{"sandbox": status, "start": map[string]any{"replaced": failure}}, nil
	}
	if pod != nil && pod.Metadata.DeletionTimestamp != nil {
		return map[string]any{"sandbox": podStatus(pod)}, nil
	}
	// Freeze one pool selection across both provisioning paths, binding
	// and the launch receipt. Workspace then pool is also the Park lock order.
	unlockPool, err := c.poolLocks.acquire(ctx, executionKey(call.Principal, call.Pool))
	if err != nil {
		return nil, err
	}
	defer unlockPool()
	record, n, err := c.parkingRecord(name)
	if err != nil || n != 0 && record.Launch.Pool != call.Pool {
		return nil, incompatibleAssignment()
	}
	prior := &record.Launch
	oldPins := prior.Claims
	persist := func() error {
		next, err := c.commitBindings(ctx, record, n, oldPins)
		if err == nil {
			n, oldPins = next, prior.Claims
		}
		return err
	}
	start := map[string]any{}
	if pod == nil {
		if err := c.store.RequireUnbound(name); err != nil {
			return nil, err
		}
		identity := call.Identity
		identity.Sandbox = name
		if pool.warmCount > 0 {
			controllerEvent(identity, "pool", "eligible", "")
			var cold, outcome string
			beforeClaim := func(p leadership.WorkspacePod) error {
				if err := c.checkStandby(ctx, call, prior, p); err != nil {
					return err
				}
				return persist()
			}
			pod, cold, outcome, err = c.warm.claimLocked(ctx, call, pool, name, desired, credential, beforeClaim)
			if err != nil {
				return nil, err
			}
			if pool.dynamicWarm && outcome != "" && desired.annotations[gitLayoutAnnotation] == "linked" {
				start["warmOutcome"] = outcome
			}
			if pod != nil {
				start["warm"] = true
				c.transition(pod, "warm-claim", "hit", "")
			} else if cold != "" {
				start["cold"] = cold
				c.reportCold(call, name, cold, outcome)
			}
		} else {
			controllerEvent(identity, "pool", "ineligible", "disabled")
		}
	}
	if pod == nil {
		selected := c.mounts.effective(call.Principal, call.Pool, pool.optional)
		if len(selected) > 0 {
			desired, err = pool.build(name, call.Principal, call.Body, selected)
			if err != nil {
				return nil, err
			}
		}
		maps.Copy(desired.annotations, launchAnnotations(call.Identity))
		if prior.pinned() {
			pins, e := (coldLaunch{}).claims(ctx, c, desired, true)
			if e != nil || !prior.retained(ctx, c) || !prior.accepts(pool, pins) || !prior.unbound(c, name) || !c.live(ctx, name) {
				return nil, incompatibleAssignment()
			}
			if err := persist(); err != nil {
				return nil, err
			}
			pod, err = c.createInSlot(ctx, desired, stampedPod(desired, stamp(desired, pins)))
		} else {
			pod, err = c.createWithSlot(ctx, desired)
		}
		if err == nil && pod != nil {
			c.transition(pod, "provision", "cold-created", "")
		}
		if errors.Is(err, leadership.ErrConflict) {
			pod, err = c.client.GetWorkspace(ctx, name)
		}
		if err != nil {
			controllerEvent(call.Identity, "provision", "failed", "unavailable")
			return nil, err
		}
		if pod == nil {
			return nil, errors.New("workspace disappeared after creation")
		}
	}
	if _, found := pod.Metadata.Annotations[gitLayoutAnnotation]; !found && c.writers.owns(pod, call.Principal) {
		return nil, &Refusal{Status: 409, Message: "This workspace was started before Git metadata protection (v0.8.10). Stop it and launch again."}
	}
	if !c.matches(pod, call.Principal, desired) {
		return nil, &Refusal{Status: 409, Message: "Remove the existing workspace before changing its pool or workspace paths."}
	}
	// A claim recovery or CREATE conflict can return a different Pod from
	// the one resolved before provisioning. Check it before binding storage.
	if !c.checkRunning(call.Principal, name, pod, recoverLaunch) {
		return nil, incompatibleAssignment()
	}
	if pod.Metadata.DeletionTimestamp == nil {
		if prior.pinned() {
			if pod.Metadata.UID != prior.PodUID {
				if _, err := c.successor(ctx, call, pod, prior); err != nil {
					return nil, err
				}
				// Provisioning must already have committed any first binding.
				// The UID-only stamp cannot recover a missing volume from a
				// prior interrupted attempt. Do not guess from today's PVC.
				if !maps.Equal(oldPins, prior.Claims) {
					return nil, incompatibleAssignment()
				}
			}
			if err := c.store.ActivateRetained(name, pod.Metadata.Name, prior.Session, pod.Metadata.UID != prior.PodUID); err != nil {
				return nil, incompatibleAssignment()
			}
		} else if err := c.store.Activate(pod.Metadata.Name, name, pool.mappings); err != nil {
			return nil, err
		}
		if call.parkingTarget {
			if err := c.pinLaunch(ctx, call, pod, record, n); err != nil {
				return nil, err
			}
		}
		if failure := c.crashes.replaced(name); failure != nil {
			start["replaced"] = failure
		}
	}
	c.touch(name, 0)
	c.observeReadiness(pod)
	body := map[string]any{"sandbox": podStatus(pod)}
	if len(start) > 0 {
		body["start"] = start
	}
	return body, nil
}

func (c *Controller) Exec(w http.ResponseWriter, r *http.Request, call Request, releaseAdmission func()) error {
	ctx := r.Context()
	name := c.workspaceName(call)
	identity := call.Identity
	identity.Sandbox = name
	if identity.ExecID == "" {
		identity.ExecID = lifecycle.NewExecID()
	}
	started := time.Now()
	exit := execstream.ExitRejected
	defer func() {
		if exit == execstream.ExitRejected && ctx.Err() != nil {
			exit = execstream.ExitDisconnected
		}
		outcome := "failed"
		if exit == execstream.ExitComplete || exit == execstream.ExitNonzero {
			outcome = "end"
		}
		elapsed := time.Since(started).Milliseconds()
		lifecycle.Write(lifecycle.Record{Identity: identity, Component: "controller", Phase: "exec", Outcome: outcome, Reason: string(exit), ElapsedMS: &elapsed})
	}()
	controllerEvent(identity, "exec", "start", "")
	unlock, err := c.acquire(ctx, name)
	if err != nil {
		return err
	}
	defer func() { unlock() }()
	name, pod, err := c.find(ctx, call.Principal, name)
	if err != nil {
		return err
	}
	if pod != nil {
		persisted := podIdentity(pod)
		if persisted.WorkspaceKey == "" {
			persisted.WorkspaceKey = identity.WorkspaceKey
		}
		persisted.ExecID = identity.ExecID
		identity = persisted
		w.Header().Set(lifecycle.PodHeader, identity.PodUID)
		w.Header().Set(lifecycle.LaunchHeader, identity.LaunchID)
		w.Header().Set(lifecycle.ReservationHeader, identity.ReservationID)
	}
	if failure := podFailure(pod); failure != nil {
		message := c.crashes.loopMessage(name, pod.Metadata.UID)
		if message == "" {
			message = fmt.Sprintf("Workspace pod failed: %s. Launch again to restart it.", failure.describe())
		}
		return &Refusal{Status: 409, Message: message}
	}
	status := podStatus(pod)
	if status == nil || !status.Ready || status.Deleting {
		return &Refusal{Status: 409, Message: "Sandbox is not ready."} // Legacy launcher retry signal.

	}
	poolName := pod.Metadata.Annotations[poolAnnotation]
	if expected := r.Header.Values("X-Paseo-Sandbox-Profile"); len(expected) > 0 && (len(expected) != 1 || expected[0] != poolName) {
		return &Refusal{Status: 409, Message: "Pool changed. Reopen the session in Paseo."}
	}
	pool, ok := c.pool(call.Principal, poolName)
	if !ok {
		return &Refusal{Status: 403, Message: "Pool access has been removed."}
	}
	if expected := r.Header.Values("X-Paseo-Sandbox-Privileged"); len(expected) > 0 && (len(expected) != 1 || expected[0] != fmt.Sprint(pool.docker)) {
		return &Refusal{Status: 409, Message: "Pool privilege changed. Reopen the session in Paseo."}
	}
	record, _, err := c.parkingRecord(name)
	if err != nil {
		return incompatibleAssignment()
	}
	if record.Launch.pinned() {
		if err := c.store.ActivateRetained(name, pod.Metadata.Name, record.Launch.Session, false); err != nil {
			return incompatibleAssignment()
		}
	} else if err := c.store.Activate(pod.Metadata.Name, name, pool.mappings); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.touch(name, 1)
	end := func() {}
	if c.leader != nil {
		end = c.leader.ExecStarted(name)
	}
	releaseAdmission()
	unlock()
	unlock = func() {}
	defer func() {
		entry := c.touch(name, -1)
		end()
		if entry.active == 0 && c.replacements.has(name) {
			go func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				if _, err := c.withLeadership(ctx, c.drainReplacements); err != nil {
					c.logError(fmt.Errorf("workspace replacement: %w", err))
				}
			}()
		}
	}()
	options := execstream.Options{Open: c.opener, Pod: pod.Metadata.Name, Root: pod.Metadata.Annotations[worktreeAnnotation],
		Workspace: name, Mappings: pool.mappings, KeepEnvironment: append(keptEnvironment(pod, pool.docker), pool.protectedEnv...), OnExit: func(result execstream.ExitClass) { exit = result }}
	err = options.Serve(w, r)
	var rejection *execstream.Rejection
	if errors.As(err, &rejection) {
		return &Refusal{Status: rejection.Status, Message: rejection.Message}
	}
	return err
}

func keptEnvironment(pod *leadership.WorkspacePod, docker bool) []string {
	env := []string{"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_SSH_COMMAND", "GIT_SSH", "GIT_CONFIG_COUNT"}
	if docker {
		env = append(env, "DOCKER_HOST", "DOCKER_CONTEXT")
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == "main" {
			for _, entry := range container.Env {
				if strings.HasPrefix(entry.Name, "GIT_") {
					env = append(env, entry.Name)
				}
			}
		}
	}
	return env
}
