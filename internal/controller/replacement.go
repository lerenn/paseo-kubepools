package controller

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
)

type replacementItem struct {
	Workspace string             `json:"workspace"`
	PodName   string             `json:"podName"`
	PodUID    string             `json:"podUid"`
	Principal string             `json:"principal"`
	Reason    string             `json:"reason"`
	Identity  lifecycle.Identity `json:"identity,omitempty"`
}

type replacementJournal interface {
	LoadHandoff() (json.RawMessage, error)
	SaveHandoff(any) error
	ClearHandoff() error
}

type replacementQueue struct {
	journal replacementJournal
	mu      sync.Mutex
	pending map[string]replacementItem
	order   []string
	running bool
}

type replacementState string

const (
	replacementBusy      replacementState = "busy"
	replacementIdle      replacementState = "idle"
	replacementProcessed replacementState = "processed"
)

type replacementResult struct {
	pending, retry, serving, retiring bool
	failure                           *Failure
}

func newReplacementQueue(journal replacementJournal) *replacementQueue {
	return &replacementQueue{journal: journal, pending: make(map[string]replacementItem)}
}

func (q *replacementQueue) enqueue(item replacementItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.pending[item.Workspace]; !ok {
		q.order = append(q.order, item.Workspace)
	}
	q.pending[item.Workspace] = item
}

func (q *replacementQueue) remove(workspace string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.removeLocked(workspace)
}

func (q *replacementQueue) removeLocked(workspace string) {
	delete(q.pending, workspace)
	if index := slices.Index(q.order, workspace); index >= 0 {
		q.order = slices.Delete(q.order, index, index+1)
	}
}

func (q *replacementQueue) has(workspace string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.pending[workspace]
	return ok
}

func (q *replacementQueue) handoff() (*replacementItem, error) {
	data, err := q.journal.LoadHandoff()
	if err != nil || len(data) == 0 {
		return nil, err
	}
	var item replacementItem
	if err := json.Unmarshal(data, &item); err != nil {
		return nil, err
	}
	if item.Workspace == "" || item.PodName == "" || item.PodUID == "" {
		return nil, errors.New("invalid workspace replacement handoff")
	}
	return &item, nil
}

func (q *replacementQueue) handoffFor(workspace string) (*replacementItem, error) {
	item, err := q.handoff()
	if err != nil || item == nil || item.Workspace != workspace {
		return nil, err
	}
	return item, nil
}

type replacePod func(item replacementItem, started bool, begin func() error) (replacementResult, error)

// run must hold the caller's mutation permit. An empty workspace selects the
// oldest eligible request. The durable handoff always takes priority.
func (q *replacementQueue) run(workspace string, eligible func(replacementItem) bool, replace replacePod) (replacementState, replacementResult, error) {
	q.mu.Lock()
	if q.running {
		q.mu.Unlock()
		return replacementBusy, replacementResult{}, nil
	}
	q.running = true
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.running = false
		q.mu.Unlock()
	}()

	item, err := q.handoff()
	if err != nil {
		return "", replacementResult{}, err
	}
	if workspace != "" && item != nil && item.Workspace != workspace {
		return replacementBusy, replacementResult{}, nil
	}
	started := item != nil
	if item == nil {
		item = q.next(workspace, eligible)
		if item == nil {
			return replacementIdle, replacementResult{}, nil
		}
	}
	result, err := replace(*item, started, func() error {
		if err := q.journal.SaveHandoff(item); err != nil {
			return err
		}
		started = true
		return nil
	})
	if err != nil {
		return "", result, err
	}
	if !result.pending && !result.retry {
		if started {
			if err := q.journal.ClearHandoff(); err != nil {
				return "", result, err
			}
		}
		q.mu.Lock()
		if q.pending[item.Workspace] == *item {
			q.removeLocked(item.Workspace)
		}
		q.mu.Unlock()
	}
	return replacementProcessed, result, nil
}

func (q *replacementQueue) next(workspace string, eligible func(replacementItem) bool) *replacementItem {
	q.mu.Lock()
	if workspace != "" {
		item, ok := q.pending[workspace]
		q.mu.Unlock()
		if !ok {
			return nil
		}
		return &item
	}
	items := make([]replacementItem, 0, len(q.order))
	for _, name := range q.order {
		items = append(items, q.pending[name])
	}
	q.mu.Unlock()
	for _, item := range items {
		if eligible == nil || eligible(item) {
			return &item
		}
	}
	return nil
}

func handoffComplete(item replacementItem, current *leadership.WorkspacePod, boundPod func(string) (string, error)) (bool, error) {
	if current != nil && current.Metadata.UID == item.PodUID {
		return false, nil
	}
	bound, err := boundPod(item.Workspace)
	return err == nil && bound != item.PodName, err
}
