package controller

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
)

type notices struct {
	mu          sync.Mutex
	transitions map[string]map[transitionKey]string
	stuck       map[string]time.Time
}

var discardReasons = map[string]string{
	"base-changed":               "its checkout is being replaced for a newer verified base",
	"readiness-timeout":          "the standby did not become ready before the deadline",
	"pod-create-failed":          "the standby could not be created",
	"reservation-assigned":       "its checkout already has an assigned pod",
	"checkout-replaced":          "a replacement checkout and standby are ready",
	"revision-replaced":          "a standby on the current runtime revision is ready",
	"duplicate-standby":          "another standby already serves this reservation",
	"reservation-gone":           "its checkout is no longer reserved on the Paseo daemon",
	"inventory-expired":          "the Paseo daemon has not refreshed its warm pool recently",
	"inventory-invalid":          "the Paseo daemon published an invalid warm pool",
	"no-inventory-after-restart": "the Paseo daemon has not published a warm pool since the controller started",
	"pod-not-live":               "the pod is not running",
	"checkout-mismatch":          "it was built for another checkout",
	"revision-mismatch":          "it was built from older settings",
	"idle-timeout":               "it was idle for the pool's idle time",
	"stranded-claim":             "its claim landed after the workspace's own pod had started",
	"deleted-by-request":         "Paseo asked to stop it",
	"pod-failed":                 "the pod failed",
	"profile-changed":            "its pool changed; the next launch starts it with the new settings",
	"controller-updated":         "it was built by an older pool controller release",
}

func (c *Controller) event(pod *leadership.WorkspacePod, reason, message, eventType string) {
	units := utf16.Encode([]rune(message))
	if len(units) > 1024 {
		message = string(utf16.Decode(units[:1024]))
	}
	// Use the client that accepted this event, even if the controller's
	// destination changes before the asynchronous delivery runs.
	client, deployment := c.client, c.deployment
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := client.CreateEvent(ctx, pod, deployment, reason, message, eventType); err != nil {
			c.logError(err)
		}
	}()
}

const (
	workspaceKeyAnnotation = "paseo.dev/lifecycle-workspace"
	launchIDAnnotation     = "paseo.dev/lifecycle-launch"
)

type transitionKey struct{ phase, reason string }

func launchAnnotations(id lifecycle.Identity) map[string]string {
	id = id.Sanitized()
	annotations := make(map[string]string, 2)
	if id.WorkspaceKey != "" {
		annotations[workspaceKeyAnnotation] = id.WorkspaceKey
	}
	if id.LaunchID != "" {
		annotations[launchIDAnnotation] = id.LaunchID
	}
	return annotations
}

func podIdentity(pod *leadership.WorkspacePod) lifecycle.Identity {
	if pod == nil {
		return lifecycle.Identity{}
	}
	return (lifecycle.Identity{
		WorkspaceKey:  pod.Metadata.Annotations[workspaceKeyAnnotation],
		LaunchID:      pod.Metadata.Annotations[launchIDAnnotation],
		ReservationID: pod.Metadata.Labels[reservationLabel],
		PodUID:        pod.Metadata.UID, Sandbox: pod.Metadata.Name,
	}).Sanitized()
}

func controllerEvent(id lifecycle.Identity, phase, outcome, reason string) {
	lifecycle.Write(lifecycle.Record{Identity: id, Component: "controller", Phase: phase, Outcome: outcome, Reason: reason})
}

func (n *notices) changed(uid, phase, outcome, reason string) bool {
	if uid == "" {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.transitions == nil {
		n.transitions = make(map[string]map[transitionKey]string)
	}
	states := n.transitions[uid]
	if states == nil {
		states = make(map[transitionKey]string)
		n.transitions[uid] = states
	}
	key := transitionKey{phase: phase, reason: reason}
	if states[key] == outcome {
		return false
	}
	states[key] = outcome
	return true
}

func (c *Controller) transition(pod *leadership.WorkspacePod, phase, outcome, reason string) bool {
	if !c.notices.changed(pod.Metadata.UID, phase, outcome, reason) {
		return false
	}
	controllerEvent(podIdentity(pod), phase, outcome, reason)
	return true
}

func (c *Controller) observeReadiness(pod *leadership.WorkspacePod) {
	if pod == nil || pod.Metadata.DeletionTimestamp != nil {
		return
	}
	outcome := "not-ready"
	if podStatus(pod).Ready {
		outcome = "ready"
	}
	c.transition(pod, "readiness", outcome, "")
}

var memoryLimit = regexp.MustCompile(`^[0-9]{1,14}(?:[KMGTPE]i?|[kmun])?$`)

func (c *Controller) reportFailure(pod *leadership.WorkspacePod, failure *Failure) {
	if !c.transition(pod, "pod", "failed", "pod-failed") {
		return
	}
	message := "The workspace pod failed."
	if (failure.Reason == "OOMKilled" || failure.LikelyOOM) && failure.Container == "main" && memoryLimit.MatchString(failure.Limit) {
		safe := Failure{Reason: "OOMKilled", Container: "main", Limit: failure.Limit, LikelyOOM: failure.LikelyOOM}
		message = "Failed: " + safe.describe() + "."
	}
	c.event(pod, "SandboxFailed", message, "Warning")
}

func (c *Controller) reportPod(pod *leadership.WorkspacePod, reason, action string) {
	phase, event, outcome := "deletion", "SandboxDeleted", "requested"
	if action == "discarded" {
		phase, event, outcome = "pool", "WarmPodDiscarded", action
	}
	if c.transition(pod, phase, outcome, reason) {
		c.event(pod, event, "Deletion requested: "+discardReasons[reason]+". Reason: "+reason+".", "Normal")
	}
}

func (c *Controller) reportCold(call Request, workspace, summary, outcome string) {
	id := call.Identity
	id.Sandbox = workspace
	switch summary {
	case "no warm pod was built for this checkout":
		outcome = "checkout-mismatch"
	case "the matching warm pod is still starting":
		outcome = "pod-starting"
	default:
		if outcome == "unavailable" {
			summary = "the warm pool was unavailable"
		} else if outcome == "incompatible" {
			summary = "the warm pod was incompatible"
		} else {
			summary = "no matching warm pod was available"
		}
	}
	controllerEvent(id, "warm-claim", "miss", outcome)
	c.event(nil, "ColdStart", "Workspace started cold: "+summary+".", "Normal")
}

func (c *Controller) reportStuck(pod *leadership.WorkspacePod) {
	now := time.Now()
	seconds := stuckTerminatingSeconds(pod, now)
	if seconds == nil {
		return
	}
	message := fmt.Sprintf("This workspace has been Terminating for %d minutes without confirmed writer termination. Session storage stays bound until the writer is gone. See docs/setup-advanced.md#recover-a-workspace-stuck-in-terminating.", *seconds/60)
	c.transition(pod, "termination", "stuck", "writer-unconfirmed")
	c.notices.mu.Lock()
	if c.notices.stuck == nil {
		c.notices.stuck = make(map[string]time.Time)
	}
	last := c.notices.stuck[pod.Metadata.UID]
	if now.Sub(last) >= time.Hour {
		c.notices.stuck[pod.Metadata.UID] = now
	}
	c.notices.mu.Unlock()
	if now.Sub(last) >= time.Hour {
		c.event(pod, "SessionWriterUnconfirmed", message, "Warning")
	}
}

func (c *Controller) pruneNotices(pods []leadership.WorkspacePod) {
	c.notices.mu.Lock()
	defer c.notices.mu.Unlock()
	live := make(map[string]bool, len(pods))
	for _, pod := range pods {
		live[pod.Metadata.UID] = true
	}
	for uid := range c.notices.transitions {
		if !live[uid] {
			delete(c.notices.transitions, uid)
		}
	}
	for uid := range c.notices.stuck {
		if !live[uid] {
			delete(c.notices.stuck, uid)
		}
	}
}
