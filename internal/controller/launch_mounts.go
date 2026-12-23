package controller

import (
	"bytes"
	"encoding/json"
	"slices"
)

// Only launchRequest's allowlisted, controller-built copy receives this key.
// The Pod builder ignores it. Store ordered approval digests, never paths or
// raw selections from the caller. The full Pod shape still has to match.
const approvalKey = "optionalMountRevisions"

func approvals(pool controllerPool, selected []mountMapping) []string {
	var result []string
	for _, m := range pool.optional {
		if slices.Contains(selected, m.mountMapping) {
			result = append(result, revision(m))
		}
	}
	return result
}

// The ordinary lifecycle follows the assignment's original selection. Park,
// Requeue and transfer instead call render with the current exact selection.
func (r coldLaunch) assignmentRender(pool controllerPool, current []mountMapping) (podManifest, error) {
	var selected []mountMapping
	if raw, ok := r.Request[approvalKey]; ok {
		var saved []string
		if json.Unmarshal(raw, &saved) != nil || len(saved) == 0 {
			return podManifest{}, errParkingUnavailable
		}
		for _, m := range pool.optional {
			if slices.Contains(saved, revision(m)) {
				selected = append(selected, m.mountMapping)
			}
		}
	} else {
		// Legacy launches have only a shape and claim pins. Pool validation
		// excludes required claims. A dedicated claim proves membership only
		// when it has one option. For shared claims require the exact current
		// selection and shape, never search through possible subsets.
		counts := map[string]int{}
		for _, m := range pool.optional {
			counts[m.ClaimName]++
		}
		for _, m := range pool.optional {
			if _, pinned := r.Claims[m.ClaimName]; pinned && (counts[m.ClaimName] == 1 || slices.Contains(current, m.mountMapping)) {
				selected = append(selected, m.mountMapping)
			}
		}
	}
	desired, _, err := r.renderSelected(pool, selected)
	if err != nil || r.verifyStorage(desired) != nil {
		return podManifest{}, errParkingUnavailable
	}
	return desired, nil
}

func (r coldLaunch) validSelection(pool controllerPool, selected []mountMapping) bool {
	raw, present := r.Request[approvalKey]
	if !present {
		return true
	}
	expected := approvals(pool, selected)
	return len(expected) > 0 && bytes.Equal(raw, wireJSON(expected))
}

// Pool serialization excludes Launch and Park while the editor checks the
// proposed selection. Never acquire a workspace lock under the pool lock.
func (c *Controller) checkMountEdit(call Request, pool controllerPool, next []mountMapping) error {
	names, err := c.store.ParkingKeys()
	if err != nil {
		return errParkingUnavailable
	}
	for name := range names {
		r, n, err := c.parkingRecord(name)
		if err != nil {
			return errParkingUnavailable
		}
		if n == 0 || r.Launch.Principal != call.Principal || r.Launch.Pool != call.Pool || !r.Launch.pinned() {
			continue
		}
		if r.State == "running" {
			_, err = r.Launch.assignmentRender(pool, next)
		} else {
			// A parked or in-flight operation must keep its exact restore shape.
			_, _, err = r.Launch.renderSelected(pool, next)
		}
		if err != nil {
			return &Refusal{Status: 409, Message: "This change would prevent verification of an existing workspace. Restore its approved mounts or finish parking and requeue it before editing."}
		}
	}
	return nil
}
