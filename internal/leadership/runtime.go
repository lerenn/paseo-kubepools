// Package leadership implements the Gateway's Kubernetes Lease handoff.
package leadership

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"
)

const (
	holderAnnotation    = "paseo.dev/holder-pod"
	candidateAnnotation = "paseo.dev/leadership-candidate"
	revisionAnnotation  = "deployment.kubernetes.io/revision"
)

type Config struct {
	Client                                     Client
	LeaseName, DeploymentName, PodName, PodUID string
	PrepareToLead                              func() error
	EnableDrainRecords                         bool
	ControllerDrainDeadline                    time.Duration
	Now                                        func() time.Time
	LogError                                   func(error)
}

type Runtime struct {
	Config
	mu                  sync.Mutex
	accepting, stopping bool
	renewed             time.Time
	epoch               int
	active              int
	wake                chan struct{}
	stopped             chan struct{}
	verified, prepared  bool
	preparedEpoch       int
	offer               *candidate
	drain               *workspaceDrain
	relinquished        bool
	stopRequestedAt     time.Time
	drainCutoff         chan struct{}
}

type candidate struct {
	UID          string `json:"uid"`
	Name         string `json:"name"`
	RestartCount int    `json:"restartCount"`
	ExpiresAt    int64  `json:"expiresAt"`
}

const (
	leaseDuration = 15 * time.Second
	stepInterval  = 2 * time.Second
)

func New(config Config) (*Runtime, error) {
	if config.Client == nil || config.LeaseName == "" || config.PodName == "" || config.PodUID == "" {
		return nil, fmt.Errorf("leadership requires Kubernetes access, a Lease name, and Pod identity")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.PrepareToLead == nil {
		config.PrepareToLead = func() error { return nil }
	}
	if config.LogError == nil {
		config.LogError = func(error) {}
	}
	runtime := &Runtime{Config: config, wake: make(chan struct{}, 1), stopped: make(chan struct{}), drainCutoff: make(chan struct{})}
	if config.EnableDrainRecords {
		client, ok := config.Client.(drainClient)
		if !ok {
			return nil, errors.New("controller leadership requires workspace drain Lease access")
		}
		runtime.drain = newWorkspaceDrain(runtime, client)
	}
	return runtime, nil
}

func (r *Runtime) Accepting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.canAccept()
}

func (r *Runtime) canAccept() bool {
	return r.accepting && !r.stopping && r.Now().Sub(r.renewed) < leaseDuration
}

func (r *Runtime) EnterMutation(ctx context.Context) (func(), bool) {
	r.mu.Lock()
	if !r.canAccept() {
		r.mu.Unlock()
		return nil, false
	}
	epoch := r.epoch
	r.mu.Unlock()

	lease, err := r.Client.Lease(ctx, r.LeaseName)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.canAccept() || r.epoch != epoch {
		return nil, false
	}
	if err != nil || lease == nil || lease.Spec.Holder != r.PodUID || lease.Spec.Transitions != epoch || expired(lease, r.Now()) {
		r.accepting = false
		return nil, false
	}
	r.active++
	return sync.OnceFunc(func() {
		r.mu.Lock()
		r.active--
		wake := !r.accepting && r.active == 0
		r.mu.Unlock()
		if wake {
			r.signal()
		}
	}), true
}

// Run must be called once. Stop requests handoff without canceling established
// streams. A shutdown timeout can cancel Run without reporting successful release.
func (r *Runtime) Run(ctx context.Context) {
	defer close(r.stopped)
	for {
		done, err := r.step(ctx)
		if err != nil {
			r.mu.Lock()
			r.accepting = false
			r.mu.Unlock()
			r.LogError(err)
		}
		if done {
			return
		}
		timer := time.NewTimer(stepInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			r.mu.Lock()
			r.accepting = false
			r.mu.Unlock()
			return
		case <-r.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (r *Runtime) Stop() <-chan struct{} {
	r.mu.Lock()
	if !r.stopping {
		r.stopRequestedAt = r.Now()
	}
	r.stopping, r.accepting = true, false
	r.mu.Unlock()
	r.signal()
	return r.stopped
}

// DrainCutoff closes only when the old controller can safely close its remaining connections.
func (r *Runtime) DrainCutoff() <-chan struct{} { return r.drainCutoff }

func (r *Runtime) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Runtime) isStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}

func (r *Runtime) step(ctx context.Context) (bool, error) {
	if !r.verified {
		if r.isStopping() {
			return true, nil
		}
		pod, err := r.Client.Pod(ctx, r.PodName)
		if err != nil {
			return false, err
		}
		if pod == nil || pod.Metadata.UID != r.PodUID {
			return false, fmt.Errorf("Downward API Pod name and UID must match this Pod in the Kubernetes API")
		}
		r.verified = true
	}

	current, err := r.Client.Lease(ctx, r.LeaseName)
	if err != nil {
		return false, err
	}
	owns := current != nil && current.Spec.Holder == r.PodUID
	if !owns && r.relinquished && r.drain != nil && r.drain.dirty() {
		if err := r.drain.publish(ctx, false); err != nil {
			return false, err
		}
	}
	if !owns && r.isStopping() {
		if r.drain == nil || !r.drain.activeOrDirty() {
			return true, nil
		}
		return r.cutOffDrain(ctx, current)
	}
	now := r.Now()
	if !owns {
		r.mu.Lock()
		r.accepting = false
		r.mu.Unlock()
		r.offer = nil
		ok, err := r.canAcquire(ctx, current, now)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, r.requestHandoff(ctx, current, now)
		}
		if r.isStopping() {
			return true, nil
		}
	}

	next := copiedLease(current, r.LeaseName)
	if !owns {
		next.Spec.Transitions++
		next.Spec.Acquired = microTime(now)
		next.Metadata.Annotations[holderAnnotation] = r.PodName
		delete(next.Metadata.Annotations, candidateAnnotation)
	}
	next.Spec.Holder = r.PodUID
	next.Spec.DurationSeconds = int(leaseDuration / time.Second)
	next.Spec.Renewed = microTime(now)
	current, err = r.Client.WriteLease(ctx, next, current == nil)
	if err != nil {
		return false, err
	}

	r.mu.Lock()
	if r.epoch != current.Spec.Transitions {
		r.accepting = false
	}
	r.epoch = current.Spec.Transitions
	r.renewed = now
	r.mu.Unlock()

	offer, err := readCandidate(current, now)
	if err != nil {
		return false, err
	}
	if offer == nil {
		offer = r.offer
	}
	if offer != nil {
		restartCount, ok, err := r.validateCandidate(ctx, r.PodName, r.PodUID, offer.Name, offer.UID)
		if err != nil {
			return false, err
		}
		if !ok || restartCount != offer.RestartCount {
			offer = nil
		}
	}
	r.offer = offer
	if r.isStopping() || offer != nil {
		return r.yield(ctx, current, offer)
	}
	if !r.prepared || r.preparedEpoch != current.Spec.Transitions {
		if err := r.PrepareToLead(); err != nil {
			return false, err
		}
		r.prepared, r.preparedEpoch = true, current.Spec.Transitions
	}
	if r.drain != nil {
		if err := r.drain.refresh(ctx); err != nil {
			return false, err
		}
		if r.relinquished {
			if err := r.drain.publish(ctx, true); err != nil {
				return false, err
			}
		}
	}
	r.relinquished = false
	r.mu.Lock()
	r.accepting = !r.stopping
	r.mu.Unlock()
	return false, nil
}

func (r *Runtime) cutOffDrain(ctx context.Context, successor *Lease) (bool, error) {
	if r.ControllerDrainDeadline <= 0 || !r.relinquished ||
		r.Now().Sub(r.stopRequestedAt) < r.ControllerDrainDeadline ||
		successor == nil || expired(successor, r.Now()) {
		return false, nil
	}
	_, valid, err := r.validateCandidate(ctx, r.PodName, r.PodUID, successor.Metadata.Annotations[holderAnnotation], successor.Spec.Holder)
	if err != nil || !valid {
		return false, err
	}
	pod, err := r.Client.Pod(ctx, successor.Metadata.Annotations[holderAnnotation])
	if err != nil || pod == nil {
		return false, err
	}
	if pod.Metadata.UID != successor.Spec.Holder || pod.Metadata.DeletionTimestamp != nil {
		return false, nil
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			r.LogError(fmt.Errorf("controller drain deadline elapsed; closing remaining connections after handoff to %s", pod.Metadata.Name))
			close(r.drainCutoff)
			return true, nil
		}
	}
	return false, nil
}

func (r *Runtime) canAcquire(ctx context.Context, lease *Lease, now time.Time) (bool, error) {
	if lease == nil {
		return true, nil
	}
	if !expired(lease, now) {
		return false, nil
	}
	if lease.Spec.Holder == "" {
		offer, err := readCandidate(lease, now)
		return err == nil && (offer == nil || offer.UID == r.PodUID), err
	}
	holderPod := lease.Metadata.Annotations[holderAnnotation]
	if holderPod == "" {
		return false, nil
	}
	pod, err := r.Client.Pod(ctx, holderPod)
	if err != nil {
		return false, err
	}
	return pod == nil || pod.Metadata.UID != lease.Spec.Holder, nil
}

func (r *Runtime) requestHandoff(ctx context.Context, lease *Lease, now time.Time) error {
	if lease == nil || lease.Spec.Holder == "" {
		return nil
	}
	offer, err := readCandidate(lease, now)
	if err != nil || offer != nil {
		return err
	}
	count, ok, err := r.validateCandidate(ctx, lease.Metadata.Annotations[holderAnnotation], lease.Spec.Holder, r.PodName, r.PodUID)
	if err != nil || !ok || r.isStopping() {
		return err
	}
	next := copiedLease(lease, r.LeaseName)
	data, err := json.Marshal(candidate{r.PodUID, r.PodName, count, now.Add(leaseDuration).UnixMilli()})
	if err != nil {
		return err
	}
	next.Metadata.Annotations[candidateAnnotation] = string(data)
	_, err = r.Client.WriteLease(ctx, next, false)
	if errors.Is(err, ErrConflict) {
		return nil
	}
	return err
}

func (r *Runtime) yield(ctx context.Context, current *Lease, offer *candidate) (bool, error) {
	r.mu.Lock()
	r.accepting = false
	active, stopping := r.active, r.stopping
	r.mu.Unlock()
	if active > 0 {
		return false, nil
	}
	if r.drain != nil {
		if err := r.drain.publish(ctx, false); err != nil {
			return false, err
		}
	}
	next := copiedLease(current, r.LeaseName)
	next.Spec.Holder, next.Spec.Renewed = "", microTime(r.Now())
	delete(next.Metadata.Annotations, candidateAnnotation)
	if offer != nil && !stopping {
		renewed := *offer
		renewed.ExpiresAt = r.Now().Add(leaseDuration).UnixMilli()
		data, err := json.Marshal(renewed)
		if err != nil {
			return false, err
		}
		next.Metadata.Annotations[candidateAnnotation] = string(data)
	}
	if _, err := r.Client.WriteLease(ctx, next, false); err != nil {
		return false, err
	}
	r.prepared = false
	r.relinquished = true
	return stopping && (r.drain == nil || !r.drain.activeOrDirty()), nil
}

func (r *Runtime) validateCandidate(ctx context.Context, oldName, oldUID, nextName, nextUID string) (int, bool, error) {
	if oldName == "" || nextName == "" || oldUID == nextUID {
		return 0, false, nil
	}
	old, err := r.Client.Pod(ctx, oldName)
	if err != nil {
		return 0, false, err
	}
	next, err := r.Client.Pod(ctx, nextName)
	if err != nil {
		return 0, false, err
	}
	if old == nil || old.Metadata.UID != oldUID || next == nil || next.Metadata.UID != nextUID ||
		next.Metadata.DeletionTimestamp != nil || len(next.Status.ContainerStatuses) == 0 ||
		next.Status.ContainerStatuses[0].State.Running == nil {
		return 0, false, nil
	}
	oldDeployment, oldRevision, err := r.deployment(ctx, old.Metadata)
	if err != nil {
		return 0, false, err
	}
	nextDeployment, nextRevision, err := r.deployment(ctx, next.Metadata)
	if err != nil {
		return 0, false, err
	}
	return next.Status.ContainerStatuses[0].RestartCount, oldDeployment != "" && oldDeployment == nextDeployment && nextRevision > oldRevision, nil
}

func (r *Runtime) deployment(ctx context.Context, metadata Metadata) (string, int64, error) {
	owner := controllerOwner(metadata, "ReplicaSet")
	if owner == nil {
		return "", 0, nil
	}
	set, err := r.Client.ReplicaSet(ctx, owner.Name)
	if err != nil {
		return "", 0, err
	}
	if set == nil || set.Metadata.UID != owner.UID {
		return "", 0, nil
	}
	deployment := controllerOwner(set.Metadata, "Deployment")
	revision, err := strconv.ParseInt(set.Metadata.Annotations[revisionAnnotation], 10, 64)
	if deployment == nil || (r.DeploymentName != "" && deployment.Name != r.DeploymentName) || err != nil || revision <= 0 {
		return "", 0, nil
	}
	return deployment.UID, revision, nil
}

func controllerOwner(metadata Metadata, kind string) *Owner {
	for _, owner := range metadata.Owners {
		if owner.Kind == kind && owner.Controller {
			return &owner
		}
	}
	return nil
}

func copiedLease(current *Lease, name string) *Lease {
	next := Lease{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"}
	if current != nil {
		next = *current
	}
	next.Metadata.Name = name
	next.Metadata.Annotations = maps.Clone(next.Metadata.Annotations)
	if next.Metadata.Annotations == nil {
		next.Metadata.Annotations = make(map[string]string)
	}
	return &next
}

func readCandidate(record *Lease, now time.Time) (*candidate, error) {
	value := record.Metadata.Annotations[candidateAnnotation]
	if value == "" {
		return nil, nil
	}
	var c candidate
	if err := json.Unmarshal([]byte(value), &c); err != nil {
		return nil, err
	}
	if c.ExpiresAt <= now.UnixMilli() {
		return nil, nil
	}
	return &c, nil
}

func expired(record *Lease, now time.Time) bool {
	renewed, err := time.Parse(time.RFC3339Nano, record.Spec.Renewed)
	return record.Spec.Holder == "" || err != nil || !renewed.Add(time.Duration(record.Spec.DurationSeconds)*time.Second).After(now)
}

func microTime(now time.Time) string { return now.UTC().Format("2006-01-02T15:04:05.000000Z") }
