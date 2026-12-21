package controller

import (
	"context"
	"encoding/json"
	"slices"
	"sync"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
)

type jobClient interface {
	ReviewPodToken(context.Context, string, string, string) (leadership.PodIdentity, error)
	CreateTemporaryJob(context.Context, any) (*leadership.TemporaryJob, error)
	GetTemporaryJob(context.Context, string) (*leadership.TemporaryJob, error)
	DeleteTemporaryJob(context.Context, *leadership.TemporaryJob) error
}

// Jobs cannot be enumerated with a get-only read grant. Reserve their
// deterministic names in the same journal as Park before contacting the API.
// An empty UID is an unresolved submission, even after a negative GET.
type jobPin struct{ Pod, ParentUID, Label, Name, UID string }

func (p jobPin) owns(job *leadership.TemporaryJob) bool {
	if job == nil {
		return false
	}
	m := job.Metadata
	return m.UID != "" && (p.UID == "" || p.UID == m.UID) && m.Name == p.Name && m.Labels[p.Label] == p.ParentUID && len(m.Owners) == 1 && m.Owners[0].APIVersion == "v1" && m.Owners[0].Kind == "Pod" && m.Owners[0].Name == p.Pod && m.Owners[0].UID == p.ParentUID
}

func (p jobPin) ownsWorker(worker *leadership.SandboxPod) bool {
	m := worker.Metadata
	if p.UID == "" || m.Name == "" || m.UID == "" || m.Labels[p.Label] != p.ParentUID || m.Labels["batch.kubernetes.io/controller-uid"] != p.UID || len(m.Owners) != 1 {
		return false
	}
	o := m.Owners[0]
	return o.Controller && o.Kind == "Job" && o.APIVersion == "batch/v1" && o.Name == p.Name && o.UID == p.UID
}

func (c *Controller) recorded(key string, pin jobPin) bool {
	r, _, err := c.parkingRecord(key)
	return err == nil && r.State == "running" && pin.UID != "" && slices.Contains(r.Jobs, pin)
}

func (c *Controller) record(ctx context.Context, key string, seq int, r parkingRecord) error {
	data, err := json.Marshal(r)
	if err != nil || ctx.Err() != nil || !c.leader.Accepting() || c.writers.busy(key) {
		return errParkingUnavailable
	}
	return c.store.AppendParking(key, seq, data)
}

// Called under the workspace lock. An uncertain create stays fenced. Never
// substitute a later object with the same name for a previously recorded UID.
func (a *workloadAPI) create(ctx context.Context, p *leadership.SandboxPod, t jobTemplate, id string, pin jobPin) (jobPin, error) {
	c := a.c
	key := slotWorkspace(p)
	r, seq, err := c.parkingRecord(key)
	if err != nil {
		return pin, err
	}
	if seq == 0 {
		r.State = "running"
		r.Launch = coldLaunch{Sandbox: key, PodUID: p.Metadata.UID, Principal: p.Metadata.Labels[principalLabel], ServiceUID: c.writers.serviceUID, Profile: p.Metadata.Annotations[profileAnnotation]}
	}
	if r.State != "running" || r.Launch.Principal != p.Metadata.Labels[principalLabel] || !r.reconcileJobs(ctx, c, p) {
		return pin, errParkingUnavailable
	}
	index := slices.IndexFunc(r.Jobs, func(old jobPin) bool { return old.Name == pin.Name })
	if index >= 0 {
		old := r.Jobs[index]
		if old.UID == "" || old.Pod != pin.Pod || old.ParentUID != pin.ParentUID || !c.jobsGone(ctx, []jobPin{old}) {
			return pin, leadership.ErrConflict
		}
		r.Jobs[index] = pin
	} else {
		index = len(r.Jobs)
		r.Jobs = append(r.Jobs, pin)
	}
	manifest := t.manifest(p, id)
	if err = c.record(ctx, key, seq, r); err != nil {
		return pin, err
	}
	if ctx.Err() != nil || !c.leader.Accepting() {
		return pin, errParkingUnavailable
	}
	job, err := c.jobs.CreateTemporaryJob(ctx, manifest)
	if err != nil {
		return pin, err
	}
	if !pin.owns(job) {
		return pin, errParkingUnavailable
	}
	pin.UID = job.Metadata.UID
	r.Jobs[index] = pin
	// Persist a confirmed response even if the caller disconnected.
	return pin, c.record(context.WithoutCancel(ctx), key, seq+1, r)
}

// A cold launch after an ordinary Stop or idle expiry can reuse a Pod
// name. Under the workspace lock, reconcile only the previous incarnation.
// Lookup operates on a copy. The next admitted mutation journals the result
// together with its own intent, leaving prior operation receipts untouched.
func (r *parkingRecord) reconcileJobs(ctx context.Context, c *Controller, p *leadership.SandboxPod) bool {
	if len(r.Jobs) == 0 {
		return true
	}
	parent := r.Jobs[0].ParentUID
	for _, pin := range r.Jobs {
		if parent == "" || pin.Pod != p.Metadata.Name || pin.ParentUID != parent || pin.UID == "" || pin.Name == "" || pin.Label == "" {
			return false
		}
	}
	if parent == p.Metadata.UID {
		return true
	}
	if p.Metadata.Name != r.Launch.Sandbox || !c.jobsGone(ctx, r.Jobs) {
		return false
	}
	r.Jobs = nil
	return true
}

func (c *Controller) jobsGone(ctx context.Context, pins []jobPin) bool {
	if len(pins) == 0 {
		return true
	}
	if c.jobs == nil {
		return false
	}
	names := map[string]bool{}
	uids := map[string]bool{}
	for _, pin := range pins {
		if pin.UID == "" {
			return false
		}
		job, err := c.jobs.GetTemporaryJob(ctx, pin.Name)
		if err != nil || job != nil {
			return false
		}
		names[pin.Name], uids[pin.UID] = true, true
	}
	// Check the complete, paginated Pod inventory. A removed label must not
	// hide an orphan worker. No worker is ever deleted by selector or by name.
	pods, err := c.client.ListSandboxPods(ctx, "")
	if err != nil {
		return false
	}
	for _, p := range pods {
		if uids[p.Metadata.Labels["batch.kubernetes.io/controller-uid"]] {
			return false
		}
		for _, o := range p.Metadata.Owners {
			if o.Kind == "Job" && (names[o.Name] || uids[o.UID]) {
				return false
			}
		}
	}
	return ctx.Err() == nil
}

func (c *Controller) ownedJobs(ctx context.Context, key, uid string, pins []jobPin) ([]*leadership.TemporaryJob, error) {
	var jobs []*leadership.TemporaryJob
	for _, pin := range pins {
		if c.jobs == nil || pin.ParentUID != uid || pin.Pod != key || pin.UID == "" {
			return nil, errParkingUnavailable
		}
		job, err := c.jobs.GetTemporaryJob(ctx, pin.Name)
		if err != nil || job != nil && !pin.owns(job) {
			return nil, errParkingUnavailable
		}
		if job != nil && job.Metadata.DeletionTimestamp == nil {
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

type workloadStreams struct {
	mu     sync.Mutex
	active map[*workloadStream]struct{}
}
type workloadStream struct {
	uid    string
	cancel context.CancelFunc
	done   chan struct{}
}

// Register while the parent lock is held. Completion must never reenter it.
func (s *workloadStreams) start(ctx context.Context, uid string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	w := &workloadStream{uid, cancel, make(chan struct{})}
	s.mu.Lock()
	if s.active == nil {
		s.active = map[*workloadStream]struct{}{}
	}
	s.active[w] = struct{}{}
	s.mu.Unlock()
	return ctx, func() {
		cancel()
		s.mu.Lock()
		delete(s.active, w)
		close(w.done)
		s.mu.Unlock()
	}
}

func (s *workloadStreams) stop(ctx context.Context, uid string) error {
	var wait []*workloadStream
	s.mu.Lock()
	for w := range s.active {
		if w.uid == uid {
			wait = append(wait, w)
		}
	}
	s.mu.Unlock()
	for _, w := range wait {
		w.cancel()
	}
	for _, w := range wait {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.done:
		}
	}
	return ctx.Err()
}
