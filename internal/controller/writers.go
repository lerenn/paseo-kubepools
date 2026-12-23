package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

const (
	managedLabel    = "app.kubernetes.io/managed-by"
	instanceLabel   = "app.kubernetes.io/instance"
	principalLabel  = "paseo.dev/principal"
	assignmentLabel = "paseo.dev/assignment"
	poolLabel       = "paseo.dev/pool"
	managedBy       = "paseo-pool-controller"
	managedSelector = managedLabel + "=" + managedBy
)

type instanceClient interface {
	GetWorkspace(context.Context, string) (*leadership.WorkspacePod, error)
	ListWorkspacePods(context.Context, string) ([]leadership.WorkspacePod, error)
	RemoveWorkspaceFinalizer(context.Context, *leadership.WorkspacePod, string) error
}

type sessionSlots interface {
	Retire(string, string) error
	UnboundOrphans(map[string]bool) ([]string, error)
	IsCreating(string) bool
}

type workspaceLock struct {
	permit     chan struct{}
	references int
}

type workspaceLocks struct {
	mu      sync.Mutex
	entries map[string]*workspaceLock
}

func (l *workspaceLocks) acquire(ctx context.Context, workspace string) (func(), error) {
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*workspaceLock)
	}
	entry := l.entries[workspace]
	if entry == nil {
		entry = &workspaceLock{permit: make(chan struct{}, 1)}
		l.entries[workspace] = entry
	}
	entry.references++
	l.mu.Unlock()

	unref := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		entry.references--
		if entry.references == 0 {
			delete(l.entries, workspace)
		}
	}
	select {
	case entry.permit <- struct{}{}:
		return func() {
			<-entry.permit
			unref()
		}, nil
	case <-ctx.Done():
		unref()
		return nil, ctx.Err()
	}
}

// Scoped to one retirement attempt. A host check must not discard an
// observed first binding or allow an append before positive termination.
type retirementCheck struct {
	stopped bool
	pins    map[string]claimPin
}

type writerManager struct {
	retirementAllowed       func(context.Context, *leadership.WorkspacePod, *retirementCheck) bool
	serviceName, serviceUID string
	client                  instanceClient
	slots                   sessionSlots
	fence                   *writerFence
	locks                   *workspaceLocks
	draining                func(string) bool
	transition              func(*leadership.WorkspacePod, string, string, string) bool
}

func (m *writerManager) owns(pod *leadership.WorkspacePod, principal string) bool {
	labels := pod.Metadata.Labels
	if m.serviceUID == "" || labels[managedLabel] != managedBy || labels[instanceLabel] != m.serviceName ||
		labels[principalLabel] != principal {
		return false
	}
	for _, owner := range pod.Metadata.Owners {
		if owner.UID == m.serviceUID {
			return true
		}
	}
	return false
}

func slotWorkspace(pod *leadership.WorkspacePod) string {
	labels := pod.Metadata.Labels
	if name, ok := labels[assignmentLabel]; ok {
		return name
	}
	if labels[poolLabel] != "" {
		return ""
	}
	return pod.Metadata.Name
}

func canRetireStorage(pod *leadership.WorkspacePod) bool {
	if pod.Metadata.DeletionTimestamp == nil {
		return false
	}
	for _, finalizer := range pod.Metadata.Finalizers {
		if finalizer == sessionstorage.Finalizer {
			return (pod.Metadata.Labels[poolLabel] != "" && pod.Metadata.Labels[assignmentLabel] == "") || pod.SessionWriterStopped()
		}
	}
	return false
}

func stuckTerminatingSeconds(pod *leadership.WorkspacePod, now time.Time) *int {
	if pod.Metadata.DeletionTimestamp == nil || pod.SessionWriterStopped() || slotWorkspace(pod) == "" {
		return nil
	}
	for _, finalizer := range pod.Metadata.Finalizers {
		if finalizer == sessionstorage.Finalizer {
			if age := now.Sub(*pod.Metadata.DeletionTimestamp); age >= 10*time.Minute {
				seconds := int(age / time.Second)
				return &seconds
			}
			break
		}
	}
	return nil
}

func (m *writerManager) busy(workspace string) bool {
	return m.draining != nil && m.draining(workspace)
}

func (m *writerManager) retireCandidate(ctx context.Context, candidate *leadership.WorkspacePod) error {
	workspace := slotWorkspace(candidate)
	key := workspace
	if key == "" {
		key = candidate.Metadata.Name
	}
	if m.busy(key) {
		return nil
	}
	release, err := m.locks.acquire(ctx, key)
	if err != nil {
		return err
	}
	defer release()
	current, err := m.client.GetWorkspace(ctx, candidate.Metadata.Name)
	if err != nil || current == nil {
		return err
	}
	if current.Metadata.UID != candidate.Metadata.UID || slotWorkspace(current) != workspace ||
		!m.owns(current, current.Metadata.Labels[principalLabel]) || m.busy(key) {
		return nil
	}
	var check retirementCheck
	if !canRetireStorage(current) {
		// Check assignment before contacting the fence. No durable changes
		// are allowed until termination has been confirmed.
		if !m.fence.eligible(current) || m.retirementAllowed != nil && !m.retirementAllowed(ctx, current, &check) {
			return nil
		}
		stopped, err := m.fence.stopped(ctx, current)
		if err != nil || !stopped {
			return err
		}
		verified := current.Metadata.ResourceVersion
		current, err = m.client.GetWorkspace(ctx, candidate.Metadata.Name)
		if err != nil || current == nil {
			return err
		}
		if current.Metadata.UID != candidate.Metadata.UID || current.Metadata.ResourceVersion != verified || m.busy(key) {
			return nil
		}
	}
	check.stopped = true
	if m.retirementAllowed != nil && !m.retirementAllowed(ctx, current, &check) {
		return nil
	}
	if m.transition != nil {
		m.transition(current, "termination", "started", "")
	}
	if err := m.slots.Retire(current.Metadata.Name, workspace); err != nil {
		if m.transition != nil {
			m.transition(current, "cleanup", "failed", "")
		}
		return err
	}
	err = m.client.RemoveWorkspaceFinalizer(ctx, current, sessionstorage.Finalizer)
	if m.transition != nil {
		if err == nil {
			m.transition(current, "cleanup", "completed", "")
		} else {
			m.transition(current, "cleanup", "failed", "")
		}
	}
	return err
}

func (m *writerManager) collectOrphan(ctx context.Context, name string) error {
	if m.busy(name) {
		return nil
	}
	release, err := m.locks.acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	pod, err := m.client.GetWorkspace(ctx, name)
	if err != nil || pod != nil {
		return err
	}
	if m.slots.IsCreating(name) || m.busy(name) {
		return nil
	}
	return m.slots.Retire(name, "")
}

// retireWriters must run inside a leader mutation permit. Pod absence alone
// never releases an assigned writer. Only slots without a binding can be GC'd.
func (m *writerManager) retireWriters(ctx context.Context, advanceReplacements func() error) error {
	selector := strings.Join([]string{managedSelector, instanceLabel + "=" + m.serviceName}, ",")
	pods, err := m.client.ListWorkspacePods(ctx, selector)
	if err != nil {
		return err
	}
	live := make(map[string]bool, len(pods))
	var problems []error
	for i := range pods {
		pod := &pods[i]
		live[pod.Metadata.Name] = true
		if canRetireStorage(pod) || m.fence.eligible(pod) {
			problems = append(problems, m.retireCandidate(ctx, pod))
		}
	}
	if err := advanceReplacements(); err != nil {
		return errors.Join(append(problems, err)...)
	}
	orphans, err := m.slots.UnboundOrphans(live)
	if err != nil {
		return errors.Join(append(problems, err)...)
	}
	for _, orphan := range orphans {
		problems = append(problems, m.collectOrphan(ctx, orphan))
	}
	return errors.Join(problems...)
}
