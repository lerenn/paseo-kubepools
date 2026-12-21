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

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/execstream"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/lifecycle"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/sessionstorage"
)

const (
	profileAnnotation         = "paseo.dev/profile"
	settingsAnnotation        = "paseo.dev/settings-revision"
	profileRevisionAnnotation = "paseo.dev/profile-revision"
	sandboxRevisionAnnotation = "paseo.dev/sandbox-pod-revision"
	gitAdminAnnotation        = "paseo.dev/git-admin"
	gitLayoutAnnotation       = "paseo.dev/git-layout"
	sshAnnotation             = "paseo.dev/ssh-files"
	submodulesAnnotation      = "paseo.dev/git-submodules"
	worktreeAnnotation        = "paseo.dev/worktree"
	repositoryAnnotation      = "paseo.dev/repository"
)

type controllerProfile struct {
	firecrackerImage                  string
	info, requiredMounts              any
	idle                              time.Duration
	docker, immediate                 bool
	warmCount                         int
	dynamicWarm                       bool
	settingsRevision, profileRevision string
	mappings                          []sessionstorage.Mapping
	optional                          []approvedMount
	build                             func(name, principal string, request map[string]json.RawMessage, optional []mountMapping) (podManifest, error)
}

type podManifest struct {
	object              any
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

type sandboxControllerClient interface {
	OpenPortForward(context.Context, string) (httpstream.Connection, error)
	GetSandbox(context.Context, string) (*leadership.SandboxPod, error)
	ListSandboxPods(context.Context, string) ([]leadership.SandboxPod, error)
	CreateSandbox(context.Context, any) (*leadership.SandboxPod, error)
	DeleteSandbox(context.Context, *leadership.SandboxPod, bool) error
	CreateEvent(context.Context, *leadership.SandboxPod, string, string, string, string) error
}

type Controller struct {
	manual               bool
	fresh                sync.Map
	dockerState          dockerStorage
	client               sandboxControllerClient
	store                *sessionstorage.Store
	leader               streamLeader
	writers              writerManager
	opener               execstream.Opener
	directExecImage      string
	principals           map[string]Principal
	profiles             map[string]controllerProfile
	mounts               mountSelections
	locks, profileLocks  workspaceLocks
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

func (c *Controller) profile(principal, name string) (controllerProfile, bool) {
	profile, exists := c.profiles[name]
	return profile, exists && slices.Contains(c.principals[principal].Profiles, name)
}

func (c *Controller) workspaceName(call Request) string {
	return sandboxName(c.writers.serviceName, call.Principal, call.Workspace)
}

func (c *Controller) Profiles(_ context.Context, call Request) (any, error) {
	profiles := make([]any, 0, len(c.principals[call.Principal].Profiles))
	for _, name := range c.principals[call.Principal].Profiles {
		profiles = append(profiles, c.profiles[name].info)
	}
	return map[string]any{"profiles": profiles}, nil
}

func (c *Controller) Mounts(_ context.Context, call Request) (any, error) {
	profile, ok := c.profile(call.Principal, call.Profile)
	if !ok {
		return nil, &Refusal{Status: 403, Message: "Profile is unavailable for this credential."}
	}
	return map[string]any{
		"required": profile.requiredMounts,
		"optional": c.mounts.available(call.Principal, call.Profile, profile.optional),
		"editable": c.mounts.name != "" && slices.Contains(c.principals[call.Principal].MountEditors, call.Profile),
		"warm":     profile.warmCount > 0,
	}, nil
}

func (c *Controller) SetMounts(ctx context.Context, call Request) (any, error) {
	profile, ok := c.profile(call.Principal, call.Profile)
	if !ok {
		return nil, &Refusal{Status: 403, Message: "Profile is unavailable for this credential."}
	}
	release, err := c.profileLocks.acquire(ctx, profileKey(call.Principal, call.Profile))
	if err != nil {
		return nil, err
	}
	defer release()
	if err := c.mounts.set(ctx, call, profile.optional, slices.Contains(c.principals[call.Principal].MountEditors, call.Profile)); err != nil {
		return nil, err
	}
	return c.Mounts(ctx, call)
}

func (c *Controller) PublishPool(ctx context.Context, call Request) (any, error) {
	profile, ok := c.profile(call.Principal, call.Profile)
	if !ok || profile.warmCount <= 0 {
		return nil, &Refusal{Status: 403, Message: "Warm pool is unavailable for this credential."}
	}
	return c.warm.publish(ctx, call, profile)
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

func (c *Controller) find(ctx context.Context, principal, workspace string) (*leadership.SandboxPod, error) {
	pod, err := c.client.GetSandbox(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if pod == nil {
		pod, err = c.warm.assigned(ctx, principal, workspace)
		if err != nil {
			return nil, err
		}
	}
	if pod != nil {
		if !c.writers.owns(pod, principal) {
			return nil, &Refusal{Status: 409, Message: "Sandbox name is already in use."}
		}
		if _, ok := c.profile(principal, pod.Metadata.Annotations[profileAnnotation]); !ok {
			return nil, &Refusal{Status: 403, Message: "Profile access has been removed."}
		}
	}
	return pod, nil
}

type sandboxStatus struct {
	Profile                 *string   `json:"profile,omitempty"`
	PodUID                  string    `json:"podUid,omitempty"`
	Phase                   string    `json:"phase"`
	Ready                   bool      `json:"ready"`
	Deleting                bool      `json:"deleting"`
	GitLayout               *string   `json:"gitLayout,omitempty"`
	GitSubmodules           *[]string `json:"gitSubmodules,omitempty"`
	StuckTerminatingSeconds *int      `json:"stuckTerminatingSeconds,omitempty"`
}

func podStatus(pod *leadership.SandboxPod) *sandboxStatus {
	if pod == nil {
		return nil
	}
	result := &sandboxStatus{PodUID: podIdentity(pod).PodUID, Phase: pod.Status.Phase, Deleting: pod.Metadata.DeletionTimestamp != nil}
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
	if value, ok := annotations[profileAnnotation]; ok {
		result.Profile = &value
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

func (c *Controller) retireDead(ctx context.Context, pod *leadership.SandboxPod, workspace string) (*Failure, bool, error) {
	failure := podFailure(pod)
	if failure == nil {
		return nil, false, nil
	}
	if !c.crashes.died(workspace, pod.Metadata.UID, *failure) {
		c.reportFailure(pod, failure)
		return failure, false, nil
	}
	err := c.client.DeleteSandbox(ctx, pod, false)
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

func (c *Controller) stale(pod *leadership.SandboxPod, principal, workspace string) *replacementItem {
	profile, ok := c.profile(principal, pod.Metadata.Annotations[profileAnnotation])
	if !ok {
		return nil
	}
	a := pod.Metadata.Annotations
	reason := ""
	switch {
	case c.releaseRevision != "" && a[sandboxRevisionAnnotation] != c.releaseRevision:
		reason = "SandboxUpdated"
	case a[settingsAnnotation] != "" && a[settingsAnnotation] != profile.settingsRevision:
		reason = "ProfileChanged"
	case a[settingsAnnotation] == "" && a[profileRevisionAnnotation] != profile.profileRevision:
		reason = "ProfileChanged"
	}
	if reason == "" {
		return nil
	}
	return &replacementItem{Workspace: workspace, Principal: principal, PodName: pod.Metadata.Name, PodUID: pod.Metadata.UID, Reason: reason, Identity: podIdentity(pod)}
}

func (c *Controller) staysAttached(item replacementItem, pod *leadership.SandboxPod) bool {
	profile, _ := c.profile(item.Principal, pod.Metadata.Annotations[profileAnnotation])
	return c.activityFor(item.Workspace).active > 0 && (item.Reason != "ProfileChanged" || !profile.immediate)
}

func (c *Controller) advanceReplacement(ctx context.Context, item replacementItem, started bool, begin func() error, launch bool) (replacementResult, error) {
	if c.writers.busy(item.Workspace) || c.parked(item.Workspace) {
		return replacementResult{retry: true}, nil
	}
	current, err := c.client.GetSandbox(ctx, item.PodName)
	if err != nil {
		return replacementResult{}, err
	}
	failure := &Failure{Reason: item.Reason}
	if current == nil || current.Metadata.UID != item.PodUID || current.Metadata.DeletionTimestamp != nil {
		if !started {
			return replacementResult{}, nil
		}
		c.crashes.replacing(item.Workspace, item.PodUID, *failure)
		retired, err := handoffComplete(item, current, c.store.BoundPod)
		if retired && err == nil {
			controllerEvent(item.Identity, "replacement", "retired", "")
		}
		return replacementResult{failure: failure, retiring: true, pending: !retired}, err
	}
	if !c.writers.owns(current, item.Principal) {
		return replacementResult{pending: started}, nil
	}
	stale := c.stale(current, item.Principal, item.Workspace)
	if !started && (stale == nil || stale.Reason != item.Reason) {
		return replacementResult{}, nil
	}
	profile, _ := c.profile(item.Principal, current.Metadata.Annotations[profileAnnotation])
	immediate := launch && item.Reason == "ProfileChanged" && profile.immediate
	if !immediate && c.activityFor(item.Workspace).active > 0 {
		return replacementResult{failure: failure, retry: true, serving: !started && c.staysAttached(item, current)}, nil
	}
	if err := begin(); err != nil {
		return replacementResult{}, err
	}
	reason := "controller-updated"
	if item.Reason == "ProfileChanged" {
		reason = "profile-changed"
	}
	c.transition(current, "replacement", "started", reason)
	if err := c.client.DeleteSandbox(ctx, current, false); err != nil {
		if !errors.Is(err, leadership.ErrConflict) {
			c.transition(current, "deletion", "failed", reason)
			return replacementResult{}, err
		}
	} else {
		c.reportPod(current, reason, "deleted")
	}
	c.crashes.replacing(item.Workspace, item.PodUID, *failure)
	return replacementResult{failure: failure, retiring: true, pending: true}, nil
}

func (c *Controller) retireStale(ctx context.Context, pod *leadership.SandboxPod, principal, workspace string, launch bool) (*replacementResult, error) {
	if pod == nil || pod.Metadata.DeletionTimestamp != nil {
		return nil, nil
	}
	item := c.stale(pod, principal, workspace)
	if item == nil {
		return nil, nil
	}
	c.replacements.enqueue(*item)
	if c.staysAttached(*item, pod) {
		return &replacementResult{serving: true}, nil
	}
	state, result, err := c.replacements.run(workspace, nil, func(item replacementItem, started bool, begin func() error) (replacementResult, error) {
		return c.advanceReplacement(ctx, item, started, begin, launch)
	})
	if err != nil {
		return nil, err
	}
	if state != replacementProcessed {
		result.pending = true
	}
	return &result, nil
}

func (c *Controller) drainReplacements(ctx context.Context) error {
	for {
		state, result, err := c.replacements.run("", func(item replacementItem) bool {
			return !c.writers.busy(item.Workspace) && c.activityFor(item.Workspace).active == 0
		}, func(item replacementItem, started bool, begin func() error) (replacementResult, error) {
			release, err := c.locks.acquire(ctx, item.Workspace)
			if err != nil {
				return replacementResult{}, err
			}
			defer release()
			return c.advanceReplacement(ctx, item, started, begin, false)
		})
		if err != nil || state != replacementProcessed || result.pending || result.retry {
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
		return map[string]any{"sandbox": nil}, nil
	}
	pod, err := c.find(ctx, call.Principal, name)
	if err != nil {
		return nil, err
	}
	if pod != nil {
		failure, replaced, err := c.retireDead(ctx, pod, name)
		if err != nil {
			return nil, err
		}
		if failure == nil {
			replacement, err := c.retireStale(ctx, pod, call.Principal, name, false)
			if err != nil {
				return nil, err
			}
			replaced = replacement != nil && replacement.retiring
		}
		if replaced {
			pod, err = c.client.GetSandbox(ctx, pod.Metadata.Name)
			if err != nil {
				return nil, err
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
	pod, err := c.find(ctx, call.Principal, name)
	if err != nil {
		return nil, err
	}
	if storage, enabled := c.dockerState.forWorkspace(name, call.Principal); enabled {
		claim, err := storage.claim(ctx)
		if err != nil {
			return nil, err
		}
		if claim != nil {
			if claim.Metadata.DeletionTimestamp == nil && claim.Metadata.Annotations[dockerStateTeardown] != "true" {
				if err := storage.client.MarkDockerStateClaim(ctx, claim, dockerStateTeardown); err != nil {
					return nil, err
				}
			}
			if err := c.finishDockerStateTeardown(ctx, storage); err != nil {
				return nil, err
			}
			c.crashes.clear(name)
			return map[string]any{"sandbox": nil}, nil
		}
	}
	if pod != nil {
		if err := c.client.DeleteSandbox(ctx, pod, false); err != nil {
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

func (c *Controller) matches(pod *leadership.SandboxPod, principal string, desired podManifest) bool {
	if !c.writers.owns(pod, principal) {
		return false
	}
	for key, value := range desired.annotations {
		got, exists := pod.Metadata.Annotations[key]
		switch key {
		case profileRevisionAnnotation, settingsAnnotation, sandboxRevisionAnnotation, sshAnnotation, submodulesAnnotation, workspaceKeyAnnotation, launchIDAnnotation:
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

func (c *Controller) createWithSlot(ctx context.Context, manifest podManifest) (*leadership.SandboxPod, error) {
	if pod, ok := manifest.object.(podspec.Pod); ok && c.directExecImage == "" && podspec.HasGoCache(pod) {
		return nil, errors.New("the Go cache volume requires direct exec for its filesystem group")
	}
	if c.directExecImage != "" {
		if err := configureDirectExec(&manifest, c.directExecImage); err != nil {
			return nil, err
		}
	}
	defer c.store.Created(manifest.name)
	if err := c.store.PrepareSlot(manifest.name); err != nil {
		return nil, err
	}
	created, err := c.client.CreateSandbox(ctx, manifest.object)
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
	profile, ok := c.profile(call.Principal, call.Profile)
	if !ok {
		return nil, &Refusal{Status: 403, Message: "Profile is unavailable for this credential."}
	}
	if raw, exists := call.Body["privileged"]; exists {
		var expected *bool
		if json.Unmarshal(raw, &expected) != nil || expected == nil || *expected != profile.docker {
			return nil, &Refusal{Status: 409, Message: "Sandbox profile privilege changed. Select the profile again in Paseo."}
		}
	}
	var credential string
	if raw, exists := call.Body["credentialRevision"]; exists {
		if json.Unmarshal(raw, &credential) != nil || !tokenHash.MatchString(credential) {
			return nil, &Refusal{Status: 400, Message: "Invalid provider revision."}
		}
	}
	desired, err := profile.build(name, call.Principal, call.Body, nil)
	if err != nil {
		message := "Invalid shared-worktree request. Check the profile's volume paths."
		if strings.Contains(err.Error(), "Git layout") || strings.Contains(err.Error(), "submodule repositories") {
			message = err.Error()
		}
		return nil, &Refusal{Status: 400, Message: message}
	}
	release, err := c.acquire(ctx, name)
	if err != nil {
		return nil, err
	}
	defer release()
	coldCreated := false
	storage, persistent := c.dockerState.forWorkspace(name, call.Principal)
	persistent = persistent && profile.docker
	if persistent {
		claim, err := storage.claim(ctx)
		if err != nil {
			return nil, err
		}
		if claim != nil && (claim.Metadata.DeletionTimestamp != nil || claim.Metadata.Annotations[dockerStateTeardown] == "true") {
			return nil, &Refusal{Status: 409, Message: "Docker state teardown is still pending."}
		}
	}
	pod, err := c.find(ctx, call.Principal, name)
	if err != nil {
		return nil, err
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
	if pod != nil && c.matches(pod, call.Principal, desired) {
		replacement, err := c.retireStale(ctx, pod, call.Principal, name, true)
		if err != nil {
			return nil, err
		}
		if replacement != nil && replacement.retiring {
			c.crashes.told(name)
			status := podStatus(pod)
			status.Deleting = true
			return map[string]any{"sandbox": status, "start": map[string]any{"replaced": replacement.failure}}, nil
		}
		if replacement != nil && !replacement.serving {
			status := podStatus(pod)
			status.Ready = false
			return map[string]any{"sandbox": status, "pending": "replacement"}, nil
		}
	}
	start := map[string]any{}
	if pod == nil {
		held, err := c.replacements.handoffFor(name)
		if err != nil {
			return nil, err
		}
		if held != nil {
			return map[string]any{"sandbox": nil, "pending": "replacement"}, nil
		}
		if err := c.store.RequireUnbound(name); err != nil {
			return nil, err
		}
		identity := call.Identity
		identity.Sandbox = name
		if profile.warmCount > 0 && !persistent && !c.manual {
			controllerEvent(identity, "pool", "eligible", "")
			var cold, outcome string
			pod, cold, outcome, err = c.warm.claim(ctx, call, profile, name, desired, credential)
			if err != nil {
				return nil, err
			}
			if profile.dynamicWarm && outcome != "" && desired.annotations[gitLayoutAnnotation] == "linked" {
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
		if c.manual && profile.docker && !persistent {
			if err := c.noPriorEngine(ctx, name); err != nil {
				return nil, err
			}
		}
		selected := c.mounts.effective(call.Principal, call.Profile, profile.optional)
		if len(selected) > 0 {
			desired, err = profile.build(name, call.Principal, call.Body, selected)
			if err != nil {
				return nil, err
			}
		}
		if persistent {
			if err := storage.prepare(ctx, &desired); err != nil {
				return nil, err
			}
		}
		maps.Copy(desired.annotations, launchAnnotations(call.Identity))
		pod, err = c.createWithSlot(ctx, desired)
		if err == nil && pod != nil {
			coldCreated = true
			c.transition(pod, "provision", "cold-created", "")
		}
		if errors.Is(err, leadership.ErrConflict) {
			pod, err = c.client.GetSandbox(ctx, name)
		}
		if err != nil {
			controllerEvent(call.Identity, "provision", "failed", "unavailable")
			return nil, err
		}
		if pod == nil {
			return nil, errors.New("sandbox disappeared after creation")
		}
	}
	if _, found := pod.Metadata.Annotations[gitLayoutAnnotation]; !found && c.writers.owns(pod, call.Principal) {
		return nil, &Refusal{Status: 409, Message: "This sandbox was started before Git metadata protection (v0.8.10). Stop it and launch again."}
	}
	if !c.matches(pod, call.Principal, desired) {
		return nil, &Refusal{Status: 409, Message: "Remove the existing sandbox before changing its profile or workspace paths."}
	}
	if pod.Metadata.DeletionTimestamp == nil {
		if err := c.store.Activate(pod.Metadata.Name, name, profile.mappings); err != nil {
			return nil, err
		}
		if c.manual && coldCreated {
			c.freshLaunch(ctx, call, pod)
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
	pod, err := c.find(ctx, call.Principal, name)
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
			message = fmt.Sprintf("Sandbox pod failed: %s. Launch again to restart it.", failure.describe())
		}
		return &Refusal{Status: 409, Message: message}
	}
	status := podStatus(pod)
	if status == nil || !status.Ready || status.Deleting {
		return &Refusal{Status: 409, Message: "Sandbox is not ready."}
	}
	profileName := pod.Metadata.Annotations[profileAnnotation]
	if expected := r.Header.Values("X-Paseo-Sandbox-Profile"); len(expected) > 0 && (len(expected) != 1 || expected[0] != profileName) {
		return &Refusal{Status: 409, Message: "Sandbox profile changed. Reopen the session in Paseo."}
	}
	profile, ok := c.profile(call.Principal, profileName)
	if !ok {
		return &Refusal{Status: 403, Message: "Profile access has been removed."}
	}
	if expected := r.Header.Values("X-Paseo-Sandbox-Privileged"); len(expected) > 0 && (len(expected) != 1 || expected[0] != fmt.Sprint(profile.docker)) {
		return &Refusal{Status: 409, Message: "Sandbox profile privilege changed. Reopen the session in Paseo."}
	}
	if stale := c.stale(pod, call.Principal, name); stale != nil {
		held, err := c.replacements.handoffFor(name)
		if err != nil {
			return err
		}
		if held != nil || !c.staysAttached(*stale, pod) {
			return &Refusal{Status: 409, Message: "Sandbox settings or release changed. Launch again to refresh the sandbox."}
		}
	}
	if err := c.store.Activate(pod.Metadata.Name, name, profile.mappings); err != nil {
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
					c.logError(fmt.Errorf("sandbox replacement: %w", err))
				}
			}()
		}
	}()
	opener, err := c.execOpener(pod)
	if err != nil {
		return err
	}
	options := execstream.Options{Open: opener, Pod: pod.Metadata.Name, Root: pod.Metadata.Annotations[worktreeAnnotation],
		Workspace: name, Mappings: profile.mappings, KeepEnvironment: keptEnvironment(pod, profile.docker), OnExit: func(result execstream.ExitClass) { exit = result }}
	err = options.Serve(w, r)
	var rejection *execstream.Rejection
	if errors.As(err, &rejection) {
		return &Refusal{Status: rejection.Status, Message: rejection.Message}
	}
	return err
}

func keptEnvironment(pod *leadership.SandboxPod, docker bool) []string {
	env := []string{"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_SSH_COMMAND", "GIT_SSH", "GIT_CONFIG_COUNT"}
	if docker {
		env = append(env, "DOCKER_HOST", "DOCKER_CONTEXT")
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == "main" {
			for _, entry := range container.Env {
				if strings.HasPrefix(entry.Name, "GIT_") || strings.HasPrefix(entry.Name, "E2E_FIRECRACKER_") {
					env = append(env, entry.Name)
				}
			}
		}
	}
	return env
}
