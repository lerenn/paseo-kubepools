package controller

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

const crashLoopWindow = 10 * time.Minute
const failureRetention = 30 * time.Minute

type Failure struct {
	Reason     string `json:"reason"`
	Container  string `json:"container,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
	Message    string `json:"message,omitempty"`
	Limit      string `json:"limit,omitempty"`
	LikelyOOM  bool   `json:"likelyOOM,omitempty"`
}

func limitMessage(message string) string {
	units := utf16.Encode([]rune(message))
	if len(units) > 200 {
		return string(utf16.Decode(units[:200]))
	}
	return message
}

func podFailure(pod *leadership.WorkspacePod) *Failure {
	if pod == nil || pod.Metadata.DeletionTimestamp != nil {
		return nil
	}
	status := pod.Status
	if status.Phase == "Failed" && status.Reason != "" {
		return &Failure{Reason: status.Reason, Message: limitMessage(status.Message)}
	}
	index := slices.IndexFunc(status.ContainerStatuses, func(container leadership.ContainerStatus) bool {
		return container.Name == "main" && container.State.Terminated != nil
	})
	if index < 0 {
		index = slices.IndexFunc(status.ContainerStatuses, func(container leadership.ContainerStatus) bool {
			return container.State.Terminated != nil
		})
	}
	var container *leadership.ContainerStatus
	if index >= 0 {
		container = &status.ContainerStatuses[index]
	} else if status.Phase == "Failed" {
		index = slices.IndexFunc(status.InitContainerStatuses, func(container leadership.ContainerStatus) bool {
			return container.State.Terminated != nil && container.State.Terminated.ExitCode != 0
		})
		if index >= 0 {
			container = &status.InitContainerStatuses[index]
		}
	}
	reason := status.Reason
	if reason == "" {
		reason = status.Phase
	}
	if container == nil {
		if status.Phase != "Failed" && status.Phase != "Succeeded" {
			return nil
		}
		return &Failure{Reason: reason, Message: limitMessage(status.Message)}
	}
	termination := container.State.Terminated
	if termination.Reason != "" {
		reason = termination.Reason
	}
	failure := &Failure{
		Reason: reason, Container: container.Name,
		ExitCode: &termination.ExitCode, FinishedAt: termination.FinishedAt,
	}
	if reason == "OOMKilled" || (reason == "Error" && termination.ExitCode == 137) {
		for _, spec := range pod.Spec.Containers {
			if spec.Name == container.Name {
				failure.Limit = spec.Resources.Limits["memory"]
				break
			}
		}
		failure.LikelyOOM = reason == "Error" && failure.Limit != ""
	}
	return failure
}

func (f Failure) describe() string {
	where := ""
	if f.Container != "" {
		where = " in " + f.Container
	}
	if f.LikelyOOM {
		return fmt.Sprintf("Killed%s (exit code 137, likely out of memory; limit %s)", where, f.Limit)
	}
	detail := ""
	switch {
	case f.Limit != "":
		detail = " (limit " + f.Limit + ")"
	case f.ExitCode != nil && f.Reason != "OOMKilled":
		detail = fmt.Sprintf(" (exit code %d)", *f.ExitCode)
	}
	if f.Message != "" {
		detail += ": " + f.Message
	}
	return f.Reason + where + detail
}

type failureRecord struct {
	failure               Failure
	uid                   string
	at, replacedAt        time.Time
	restartedMinutes      int
	looped, told, planned bool
}

type lastFailure struct {
	Failure
	At       string `json:"at"`
	PodUID   string `json:"podUid"`
	Replaced bool   `json:"replaced"`
}

type crashTracker struct {
	now     func() time.Time
	mu      sync.Mutex
	records map[string]*failureRecord
}

func newCrashTracker(now func() time.Time) *crashTracker {
	return &crashTracker{now: now, records: make(map[string]*failureRecord)}
}

// died returns whether the Pod may be replaced. Retrying deletion of the
// same UID keeps the existing crash-loop determination and notification.
func (c *crashTracker) died(workspace, uid string, failure Failure) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	previous := c.records[workspace]
	if previous != nil && previous.uid == uid {
		return !previous.looped
	}
	now := c.now()
	record := &failureRecord{failure: failure, uid: uid, at: now}
	if previous != nil && !previous.replacedAt.IsZero() && !previous.planned && now.Sub(previous.replacedAt) < crashLoopWindow {
		record.looped = true
		record.restartedMinutes = max(1, int(math.Round(now.Sub(previous.replacedAt).Minutes())))
	}
	c.records[workspace] = record
	return !record.looped
}

func (c *crashTracker) replacing(workspace, uid string, failure Failure) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if record := c.records[workspace]; record == nil || record.uid != uid {
		c.records[workspace] = &failureRecord{failure: failure, uid: uid, at: c.now(), planned: true}
	}
}

func (c *crashTracker) told(workspace string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if record := c.records[workspace]; record != nil {
		record.told = true
	}
}

func (c *crashTracker) replaced(workspace string) *Failure {
	c.mu.Lock()
	defer c.mu.Unlock()
	record := c.records[workspace]
	if record == nil || record.looped || !record.replacedAt.IsZero() {
		return nil
	}
	record.replacedAt = c.now()
	if record.told || record.replacedAt.Sub(record.at) > failureRetention {
		return nil
	}
	record.told = true
	failure := record.failure
	return &failure
}

func (c *crashTracker) loopMessage(workspace, uid string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	record := c.records[workspace]
	if record == nil || !record.looped || (uid != "" && record.uid != uid) {
		return ""
	}
	return fmt.Sprintf("The workspace crashed again (%s) %d min after it was restarted, so it is not restarted again. Raise the pool's limits if needed, then stop the workspace in Paseo and launch again.",
		record.failure.describe(), record.restartedMinutes)
}

func (c *crashTracker) last(workspace string) *lastFailure {
	c.mu.Lock()
	defer c.mu.Unlock()
	record := c.records[workspace]
	if record == nil || c.now().Sub(record.at) > failureRetention {
		return nil
	}
	return &lastFailure{
		Failure: record.failure,
		At:      record.at.UTC().Format("2006-01-02T15:04:05.000Z"),
		PodUID:  record.uid, Replaced: !record.looped,
	}
}

func (c *crashTracker) clear(workspace string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.records, workspace)
}

func (c *crashTracker) prune() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for name, record := range c.records {
		at := record.at
		if record.replacedAt.After(at) {
			at = record.replacedAt
		}
		if !record.looped && now.Sub(at) > max(crashLoopWindow, failureRetention) {
			delete(c.records, name)
		}
	}
}
