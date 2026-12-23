package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/parking"
)

// A running journal entry confirms slot restoration, not Pod readiness.
// Keep positive observations attached to their own Requeue, even after
// another launch changes the physical writer or a later Park is accepted.
type readyReceipt struct {
	OperationID string
	PodUID      string
}

// During restore the on-disk launch still describes the parked writer.
func (r parkingRecord) writerOperation() int {
	i := len(r.History) - 1
	switch r.State {
	case "restoring":
		i -= 2
	case "parking":
		i--
	}
	if i < r.Prior {
		return -1
	}
	return i
}

func (r parkingRecord) validReceipts() bool {
	if r.Prior < 0 || r.Prior > len(r.History) || r.Prior%2 != 0 ||
		!parking.ValidHistory(r.History, r.State == "parking") {
		return false
	}
	writer := r.writerOperation()
	seen := make(map[string]bool, len(r.Ready))
	next := 0
	for i, op := range r.History {
		if next == len(r.Ready) || r.Ready[next].OperationID != op.ID {
			continue
		}
		uid := r.Ready[next].PodUID
		if op.Action != "requeue" || r.State == "restoring" && i == len(r.History)-1 ||
			uid == "" || strings.TrimSpace(uid) != uid || seen[uid] ||
			(i == writer) != (uid == r.Launch.PodUID) {
			return false
		}
		seen[uid] = true
		next++
	}
	return next == len(r.Ready)
}

// Accept both original journal encodings (ordinary append and offline
// transfer). Reject duplicate, misspelled or unrecognized receipt fields.
func decodeRecord(data []byte, r *parkingRecord) bool {
	if json.Unmarshal(data, r) != nil || !r.validReceipts() {
		return false
	}
	encoded, err := json.Marshal(r)
	return err == nil && (bytes.Equal(data, encoded) || bytes.Equal(data, wireJSON(r)))
}

func (r parkingRecord) confirmed(id string) bool {
	return slices.ContainsFunc(r.Ready, func(receipt readyReceipt) bool { return receipt.OperationID == id })
}

// Only call at an admitted mutation boundary, under the workspace lock.
// Passive reads can report live readiness but cannot manufacture a receipt.
func (r *parkingRecord) observeReady(c *Controller, p *leadership.WorkspacePod) bool {
	i := r.writerOperation()
	if r.State != "running" || i < 0 || r.confirmed(r.History[i].ID) || !r.Launch.matches(c, p) ||
		p.Status.Phase != "Running" || !podStatus(p).Ready {
		return false
	}
	inode, err := c.store.SessionInode(r.Launch.Sandbox, r.Launch.physical())
	if err != nil || inode != r.Launch.Session {
		return false
	}
	r.Ready = append(r.Ready, readyReceipt{OperationID: r.History[i].ID, PodUID: p.Metadata.UID})
	return true
}

// Stop and idle expiry can be the last authorized observation of a
// previously Pending writer. Never infer readiness from its successor.
func (c *Controller) recordReady(ctx context.Context, name string, p *leadership.WorkspacePod) error {
	if c.store == nil {
		return nil
	}
	r, n, err := c.parkingRecord(name)
	if err != nil || n == 0 || !r.observeReady(c, p) {
		return err
	}
	return c.record(ctx, name, n, r)
}
