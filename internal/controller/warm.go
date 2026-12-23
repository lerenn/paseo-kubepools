package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
	"github.com/lerenn/paseo-kubepools/internal/podspec"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

const (
	reservationLabel      = "paseo.dev/reservation"
	poolRevision          = "paseo.dev/pool-revision"
	inventoryTTL          = 30 * time.Second
	inventoryCleanupGrace = 2 * time.Minute
	warmReadyTimeout      = 5 * time.Minute
)

var reservationID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type reservation struct {
	id, root, gitDir string
	retireFor        string
	baseStale        bool
	claimed          bool
	request          map[string]json.RawMessage
	staged           podManifest
}

type reservationInput struct {
	BaseStale  bool            `json:"baseStale,omitempty"`
	RetireFor  string          `json:"retireFor,omitempty"`
	ID         string          `json:"id"`
	Root       string          `json:"root"`
	GitDir     *string         `json:"gitDir"`
	Claimed    *bool           `json:"claimed"`
	Submodules json.RawMessage `json:"submodules"`
}

type warmProblem struct {
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

type warmRetry struct {
	at       time.Time
	failures int
}

type warmInventory struct {
	principal, name, credential string
	pool                        controllerPool
	reservations                []reservation
	until                       time.Time
	replaced, discarded         map[string]warmProblem
	invalid                     string
	target                      int
	retries                     map[string]warmRetry
}

type warmClient interface {
	ListWorkspacePods(context.Context, string) ([]leadership.WorkspacePod, error)
	ClaimWorkspace(context.Context, *leadership.WorkspacePod, map[string]string, map[string]string) (*leadership.WorkspacePod, error)
	DeleteWorkspace(context.Context, *leadership.WorkspacePod, bool) error
}

type warmPool struct {
	client     warmClient
	create     func(context.Context, podManifest) (*leadership.WorkspacePod, error)
	report     func(*leadership.WorkspacePod, string, string)
	controller *Controller
	started    time.Time
	mu         sync.Mutex
	inventory  map[string]*warmInventory
}

func executionKey(principal, name string) string { return string(wireJSON([]string{principal, name})) }
func (w *warmPool) item(principal, name string) *warmInventory {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.inventory[executionKey(principal, name)]
}
func (w *warmPool) set(item *warmInventory) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.inventory[executionKey(item.principal, item.name)] = item
}
func (w *warmPool) list(ctx context.Context, principal, filter string) ([]leadership.WorkspacePod, error) {
	return w.client.ListWorkspacePods(ctx, managedSelector+","+instanceLabel+"="+w.controller.writers.serviceName+
		","+principalLabel+"="+principal+","+filter)
}
func (w *warmPool) assigned(ctx context.Context, principal, workspace string) (*leadership.WorkspacePod, error) {
	pods, err := w.list(ctx, principal, assignmentLabel+"="+workspace)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, nil
	}
	if len(pods) != 1 || !w.controller.writers.owns(&pods[0], principal) || pods[0].Metadata.Labels[assignmentLabel] != workspace {
		return nil, identityConflict()
	}
	return &pods[0], nil
}

func validPath(value string) bool {
	return strings.HasPrefix(value, "/") && !strings.HasSuffix(value, "/") && len(value) <= 4096 &&
		!strings.ContainsRune(value, 0) && path.Clean(value) == value
}
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func decodeReservations(call Request, pool controllerPool) ([]reservation, int, error) {
	var input []reservationInput
	if err := json.Unmarshal(call.Body["reservations"], &input); err != nil || input == nil || len(input) > 2*pool.warmCount+8 {
		return nil, 0, errors.New("Invalid warm pool reservations.")
	}
	ids, roots := map[string]bool{}, map[string]bool{}
	unclaimed := 0
	retiring := map[string]string{}
	replacements := map[string]bool{}
	result := make([]reservation, 0, len(input))
	for _, entry := range input {
		if !reservationID.MatchString(entry.ID) || ids[entry.ID] || !validPath(entry.Root) || entry.Claimed == nil {
			return nil, 0, errors.New("Invalid warm pool reservation.")
		}
		ids[entry.ID] = true
		if roots[entry.Root] {
			return nil, 0, errors.New("Warm pool reservations must use distinct checkouts.")
		}
		roots[entry.Root] = true
		if entry.RetireFor != "" {
			if *entry.Claimed || replacements[entry.RetireFor] || entry.RetireFor == entry.ID {
				return nil, 0, errors.New("Invalid warm pool handoff.")
			}
			retiring[entry.ID] = entry.RetireFor
			replacements[entry.RetireFor] = true
		} else if !*entry.Claimed {
			unclaimed++
		}
		git := map[string]any{"layout": "none"}
		request := map[string]json.RawMessage{"root": wireJSON(entry.Root)}
		gitDir := ""
		if entry.GitDir != nil {
			gitDir = *entry.GitDir
			if !validPath(gitDir) || !strings.HasSuffix(gitDir, "/.git") || pathsOverlap(entry.Root, gitDir) {
				return nil, 0, errors.New("Invalid warm pool reservation.")
			}
			git = map[string]any{"layout": "linked", "parked": true, "admin": entry.ID}
			if len(entry.Submodules) > 0 && string(entry.Submodules) != "null" {
				git["submodules"] = entry.Submodules
			}
			request["gitDir"] = wireJSON(gitDir)
		}
		if ssh := call.Body["ssh"]; len(ssh) > 0 {
			request["ssh"] = ssh
		}
		request["git"] = wireJSON(git)
		manifest, err := pool.build(workspaceid.Prefix+entry.ID, call.Principal, request, nil)
		if err != nil {
			return nil, 0, err
		}
		result = append(result, reservation{id: entry.ID, retireFor: entry.RetireFor, baseStale: entry.BaseStale, root: entry.Root, gitDir: gitDir, claimed: *entry.Claimed, request: request, staged: manifest})
	}
	target := unclaimed
	if raw, ok := call.Body["standbyTarget"]; ok {
		var requested *int
		if json.Unmarshal(raw, &requested) != nil || requested == nil {
			return nil, 0, errors.New("Invalid warm pool standby target.")
		}
		target = *requested
	}
	if target < unclaimed || target > pool.warmCount || len(retiring) > target {
		return nil, 0, errors.New("Warm pool reservations exceed the standby or surge budget.")
	}
	for id := range replacements {
		if retiring[id] != "" || !slices.ContainsFunc(result, func(entry reservation) bool {
			return entry.id == id && !entry.claimed && !entry.baseStale
		}) {
			return nil, 0, errors.New("Warm pool handoff requires an unclaimed replacement.")
		}
	}
	return result, target, nil
}

func (w *warmPool) revision(current *warmInventory, credential string) (string, map[string]string, []mountMapping) {
	if credential == "" {
		credential = current.credential
	}
	selected := w.controller.mounts.effective(current.principal, current.name, current.pool.optional)
	shape := "git-protection-2"
	if w.controller.releaseRevision != "" {
		shape += ":" + w.controller.releaseRevision
	}
	base := revision([]string{current.pool.executionRevision, credential})
	short := func(value string) string { return revision([]string{value})[:16] }
	return revision([]any{base, selected, shape}), map[string]string{
		"paseo.dev/rev-profile":     short(current.pool.executionRevision),
		"paseo.dev/rev-credentials": short(credential),
		"paseo.dev/rev-mounts":      short(string(wireJSON(selected))),
		"paseo.dev/rev-shape":       shape,
	}, selected
}

func checkoutMismatch(pod *leadership.WorkspacePod, desired podManifest) []string {
	fields := []struct{ annotation, name string }{
		{worktreeAnnotation, "worktree"}, {repositoryAnnotation, "repository"}, {gitLayoutAnnotation, "git-layout"},
		{gitAdminAnnotation, "git-admin"}, {sshAnnotation, "ssh-files"}, {submodulesAnnotation, "git-submodules"},
	}
	var mismatches []string
	for _, field := range fields {
		actual, exists := pod.Metadata.Annotations[field.annotation]
		want := desired.annotations[field.annotation]
		if field.annotation == gitAdminAnnotation {
			if desired.annotations[gitLayoutAnnotation] == "linked" && (!exists || !sameGitAdmin(actual, want)) {
				mismatches = append(mismatches, field.name)
			}
		} else if !exists || actual != want {
			mismatches = append(mismatches, field.name)
		}
	}
	return mismatches
}

func warmMismatch(pod *leadership.WorkspacePod, desired podManifest, revision string, wanted map[string]string) *warmProblem {
	if pod.Metadata.DeletionTimestamp != nil || slices.Contains([]string{"Failed", "Succeeded"}, pod.Status.Phase) {
		detail := strings.Trim(strings.Join([]string{pod.Status.Phase, pod.Status.Reason}, "/"), "/")
		if pod.Metadata.DeletionTimestamp != nil {
			detail = "deleting"
		}
		return &warmProblem{Reason: "pod-not-live", Detail: detail}
	}
	if fields := checkoutMismatch(pod, desired); len(fields) > 0 {
		return &warmProblem{Reason: "checkout-mismatch", Detail: strings.Join(fields, ", ")}
	}
	if pod.Metadata.Annotations[poolRevision] != revision {
		changes := []struct{ key, name string }{
			{"paseo.dev/rev-profile", "profile"}, {"paseo.dev/rev-credentials", "credentials/provider files"},
			{"paseo.dev/rev-mounts", "optional mounts"}, {"paseo.dev/rev-shape", "pod shape"},
		}
		changed := []string{}
		for _, change := range changes {
			actual, exists := pod.Metadata.Annotations[change.key]
			if !exists {
				return &warmProblem{Reason: "revision-mismatch", Detail: "built by an older controller"}
			}
			if actual != wanted[change.key] {
				changed = append(changed, change.name)
			}
		}
		detail := "built by an older controller"
		if len(changed) > 0 {
			detail = strings.Join(changed, ", ") + " changed"
		}
		return &warmProblem{Reason: "revision-mismatch", Detail: detail}
	}
	return nil
}

// A rollout can explicitly approve one previous runtime. All independently
// recorded checkout, pool, credential and mount checks still apply.
func (w *warmPool) compatiblePrevious(pod *leadership.WorkspacePod, problem *warmProblem, wanted map[string]string) bool {
	if problem == nil || problem.Reason != "revision-mismatch" || w.controller.warmPreviousRevision == "" ||
		!strings.HasPrefix(wanted["paseo.dev/rev-shape"], "git-protection-2:") {
		return false
	}
	old := pod.Metadata.Annotations
	return old["paseo.dev/rev-shape"] == "git-protection-2:"+w.controller.warmPreviousRevision &&
		old["paseo.dev/rev-shape"] != wanted["paseo.dev/rev-shape"] &&
		old["paseo.dev/rev-profile"] == wanted["paseo.dev/rev-profile"] &&
		old["paseo.dev/rev-credentials"] == wanted["paseo.dev/rev-credentials"] &&
		old["paseo.dev/rev-mounts"] == wanted["paseo.dev/rev-mounts"]
}

func (current *warmInventory) retry(id string, problem warmProblem) {
	retry := current.retries[id]
	retry.failures = min(retry.failures+1, 5)
	retry.at = time.Now().Add(min(5*time.Second<<uint(retry.failures-1), time.Minute))
	current.retries[id] = retry
	current.discarded[id] = problem
}

func (w *warmPool) reconcile(ctx context.Context, current *warmInventory) (map[string]string, error) {
	now := time.Now()
	valid := current.until.After(now)
	// A late refresh prevents claims immediately. Keep the existing pods briefly
	// so a slow checkout verification does not force another provisioning cycle.
	if !valid && current.invalid == "" && current.until.Add(inventoryCleanupGrace).After(now) {
		return nil, nil
	}
	c := w.controller
	rev, components, selected := w.revision(current, "")
	pending := map[string]reservation{}
	if valid {
		for _, entry := range current.reservations {
			pending[entry.id] = entry
		}
	}
	states := map[string]string{}
	replenishing := false
	pods, err := w.list(ctx, current.principal, poolLabel+"="+current.name)
	if err != nil {
		return nil, err
	}
	assigned := w.assignedReservations(pods, current.principal)
	fresh, previous := map[string]leadership.WorkspacePod{}, map[string]leadership.WorkspacePod{}
	blocked := map[string]bool{}
	live := 0
	discard := func(pod *leadership.WorkspacePod, problem warmProblem) error {
		if err := w.client.DeleteWorkspace(ctx, pod, true); err != nil {
			if errors.Is(err, leadership.ErrConflict) {
				return nil
			}
			c.transition(pod, "pool", "failed", problem.Reason)
			return err
		}
		w.report(pod, problem.Reason, "discarded")
		if id := pod.Metadata.Labels[reservationLabel]; pending[id].id != "" {
			if problem.Reason == "readiness-timeout" || problem.Reason == "pod-not-live" {
				current.retry(id, problem)
			} else {
				current.discarded[id] = problem
			}
		}
		return nil
	}
	for _, pod := range pods {
		if !c.writers.owns(&pod, current.principal) {
			continue
		}
		id := pod.Metadata.Labels[reservationLabel]
		entry, found := pending[id]
		if _, claimed := pod.Metadata.Labels[assignmentLabel]; claimed {
			if found {
				states[id] = "assigned"
				replenishing = true
			}
			continue
		}
		live++
		if pod.Metadata.DeletionTimestamp != nil {
			blocked[id] = true
			if found && entry.retireFor != "" && !assigned[id] {
				states[id] = "retiring"
			}
			continue
		}
		var problem *warmProblem
		switch {
		case current.invalid != "":
			problem = &warmProblem{Reason: "inventory-invalid", Detail: current.invalid}
		case !valid:
			problem = &warmProblem{Reason: "inventory-expired"}
		case !found:
			problem = &warmProblem{Reason: "reservation-gone"}
		case assigned[id]:
			problem = &warmProblem{Reason: "reservation-assigned"}
		default:
			problem = warmMismatch(&pod, entry.staged, rev, components)
		}
		ready := podStatus(&pod).Ready
		if (problem == nil || w.compatiblePrevious(&pod, problem, components)) && !ready &&
			pod.Metadata.CreationTimestamp != nil && time.Since(*pod.Metadata.CreationTimestamp) >= warmReadyTimeout {
			problem = &warmProblem{Reason: "readiness-timeout"}
		}
		switch {
		case problem == nil && fresh[id].Metadata.Name == "":
			fresh[id] = pod
			c.observeReadiness(&pod)
		case ready && w.compatiblePrevious(&pod, problem, components) && previous[id].Metadata.Name == "":
			previous[id] = pod
			c.observeReadiness(&pod)
		default:
			if problem == nil {
				problem = &warmProblem{Reason: "duplicate-standby"}
			}
			blocked[id] = true
			if err := discard(&pod, *problem); err != nil {
				return nil, err
			}
			if found && entry.retireFor != "" && !assigned[id] {
				states[id] = "retiring"
			}
		}
	}
	for _, entry := range current.reservations {
		id := entry.id
		if _, ok := pending[id]; !ok || assigned[id] {
			continue
		}
		newPod, hasFresh := fresh[id]
		oldPod, hasPrevious := previous[id]
		replacement, replacementExists := fresh[entry.retireFor]
		replacementReady := replacementExists && podStatus(&replacement).Ready
		if entry.retireFor != "" && replacementReady {
			if states[id] == "" {
				states[id] = "retired"
			}
			for _, pod := range []leadership.WorkspacePod{newPod, oldPod} {
				if pod.Metadata.Name != "" {
					if err := discard(&pod, warmProblem{Reason: "checkout-replaced"}); err != nil {
						return nil, err
					}
					states[id] = "retiring"
				}
			}
			continue
		}
		ready := hasFresh && podStatus(&newPod).Ready
		if ready {
			delete(current.retries, id)
		}
		if ready && hasPrevious {
			if err := discard(&oldPod, warmProblem{Reason: "revision-replaced"}); err != nil {
				return nil, err
			}
		}
		switch {
		case entry.baseStale:
			states[id] = "preparing"
		case ready || hasPrevious:
			states[id] = "ready"
		case hasFresh:
			states[id] = "starting"
		}
	}
	// Count terminating pods too. A concurrent assignment can only lower this
	// count; the next list observes it before allowing another create.
	for _, entry := range current.reservations {
		if _, ok := pending[entry.id]; !ok || entry.claimed || assigned[entry.id] ||
			entry.retireFor != "" || entry.baseStale || blocked[entry.id] || fresh[entry.id].Metadata.Name != "" ||
			live >= 2*current.target || current.retries[entry.id].at.After(time.Now()) {
			continue
		}
		random := make([]byte, 16)
		if _, err := rand.Read(random); err != nil {
			return nil, err
		}
		manifest, err := current.pool.build(workspaceid.Prefix+hex.EncodeToString(random), current.principal, entry.request, selected)
		if err != nil {
			return nil, err
		}
		manifest.labels[poolLabel], manifest.labels[reservationLabel] = current.name, entry.id
		manifest.annotations[poolRevision] = rev
		for field, value := range components {
			manifest.annotations[field] = value
		}
		// A failed response may still have created a pod. Charge the slot until the next list.
		live++
		pod, err := w.create(ctx, manifest)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			current.retry(entry.id, warmProblem{Reason: "pod-create-failed"})
			controllerEvent(lifecycle.Identity{ReservationID: entry.id}, "pool", "failed", "pod-create-failed")
			continue
		}
		if pod != nil {
			c.transition(pod, "pool", "enqueued", "")
		}
		if states[entry.id] != "ready" {
			states[entry.id] = "starting"
		}
		if old, ok := current.discarded[entry.id]; ok {
			current.replaced[entry.id] = old
			if pod != nil {
				c.transition(pod, "pool", "replenished", old.Reason)
			}
			delete(current.discarded, entry.id)
		} else if pod != nil && previous[entry.id].Metadata.Name != "" {
			c.transition(pod, "pool", "replenished", "revision-mismatch")
		} else if pod != nil && slices.ContainsFunc(current.reservations, func(outgoing reservation) bool {
			return outgoing.retireFor == entry.id
		}) {
			c.transition(pod, "pool", "replenished", "checkout-replaced")
		} else if pod != nil && replenishing {
			c.transition(pod, "pool", "replenished", "assigned")
		}
	}
	return states, nil
}

func (w *warmPool) publish(ctx context.Context, call Request, pool controllerPool) (any, error) {
	release, err := w.controller.poolLocks.acquire(ctx, executionKey(call.Principal, call.Pool))
	if err != nil {
		return nil, err
	}
	defer release()
	current := &warmInventory{principal: call.Principal, name: call.Pool, pool: pool, replaced: make(map[string]warmProblem), discarded: make(map[string]warmProblem), retries: make(map[string]warmRetry)}
	var decodeErr error
	if json.Unmarshal(call.Body["credentialRevision"], &current.credential) != nil || !tokenHash.MatchString(current.credential) {
		decodeErr = errors.New("Invalid provider revision.")
	} else {
		if _, decodeErr = podspec.ParseSSHFiles(call.Body["ssh"]); decodeErr == nil {
			current.reservations, current.target, decodeErr = decodeReservations(call, pool)
		}
	}
	if decodeErr != nil {
		current.invalid = limitMessage(decodeErr.Error())
		w.set(current)
		_, _ = w.reconcile(ctx, current)
		return nil, &Refusal{Status: 400, Message: decodeErr.Error()}
	}
	if previous := w.item(call.Principal, call.Pool); previous != nil {
		current.replaced, current.discarded, current.retries = previous.replaced, previous.discarded, previous.retries
	}
	current.until = time.Now().Add(inventoryTTL)
	w.set(current)
	states, err := w.reconcile(ctx, current)
	if err != nil {
		return nil, &Refusal{Status: 503, Message: "Could not reconcile the warm pool."}
	}
	result := make([]map[string]any, 0, len(current.reservations))
	published := map[string]bool{}
	for _, entry := range current.reservations {
		state := states[entry.id]
		if state == "" {
			state = "absent"
		}
		body := map[string]any{"id": entry.id, "state": state}
		if entry.baseStale && state != "assigned" && state != "retired" {
			body["preparing"] = warmProblem{Reason: "base-changed"}
		} else if state == "starting" || state == "absent" || (state == "ready" && current.retries[entry.id].failures > 0) {
			problem, ok := current.discarded[entry.id]
			if !ok {
				problem, ok = current.replaced[entry.id]
			}
			if !ok {
				problem = warmProblem{Reason: "pod-starting"}
			}
			body["preparing"] = problem
		}
		if problem, ok := current.replaced[entry.id]; ok {
			body["replaced"] = problem
		}
		result = append(result, body)
		published[entry.id] = true
	}
	clear(current.replaced)
	for id := range current.discarded {
		if !published[id] {
			delete(current.discarded, id)
		}
	}
	for id := range current.retries {
		if !published[id] {
			delete(current.retries, id)
		}
	}
	return map[string]any{"reservations": result}, nil
}

func (w *warmPool) assignedReservations(pods []leadership.WorkspacePod, principal string) map[string]bool {
	assigned := map[string]bool{}
	for _, pod := range pods {
		if w.controller.writers.owns(&pod, principal) && pod.Metadata.Labels[assignmentLabel] != "" {
			assigned[pod.Metadata.Labels[reservationLabel]] = true
		}
	}
	return assigned
}

func (w *warmPool) claimLocked(ctx context.Context, call Request, pool controllerPool, workspace string, desired podManifest, credential string, beforeClaim func(leadership.WorkspacePod) error) (*leadership.WorkspacePod, string, string, error) {
	// Launch holds the pool lock through assignment and session binding.
	existing, err := w.assigned(ctx, call.Principal, workspace)
	if err != nil {
		pod, summary, err := w.recoverClaim(ctx, call.Principal, workspace, err)
		return pod, summary, "unavailable", err
	}
	if existing != nil {
		return existing, "", "", nil
	}
	current := w.item(call.Principal, call.Pool)
	switch {
	case current == nil:
		return nil, "the Paseo daemon has not published a warm pool since the controller started", "unavailable", nil
	case current.invalid != "":
		return nil, "the Paseo daemon published an invalid warm pool (" + current.invalid + ")", "unavailable", nil
	case !current.until.After(time.Now()):
		return nil, "the Paseo daemon has not refreshed its warm pool recently", "unavailable", nil
	}
	if credential != "" && credential != current.credential {
		return nil, "the current provider files have not been published to the warm pool", "incompatible", nil
	}
	rev, components, _ := w.revision(current, credential)
	pods, err := w.list(ctx, call.Principal, poolLabel+"="+call.Pool)
	if err != nil {
		pod, summary, err := w.recoverClaim(ctx, call.Principal, workspace, err)
		return pod, summary, "unavailable", err
	}
	summary := "no warm pod was available for this pool"
	own := ""
	outcome := "empty"
	assigned := w.assignedReservations(pods, call.Principal)
	// Prefer a Ready current-runtime pod when a rollout briefly has both versions.
	slices.SortStableFunc(pods, func(a, b leadership.WorkspacePod) int {
		aCurrent := a.Metadata.Annotations[poolRevision] == rev
		bCurrent := b.Metadata.Annotations[poolRevision] == rev
		switch {
		case aCurrent && !bCurrent:
			return -1
		case bCurrent && !aCurrent:
			return 1
		default:
			return 0
		}
	})
	for _, pod := range pods {
		_, hasAssignment := pod.Metadata.Labels[assignmentLabel]
		if hasAssignment || !w.controller.writers.owns(&pod, call.Principal) || assigned[pod.Metadata.Labels[reservationLabel]] {
			continue
		}
		summary = "no warm pod was built for this checkout"
		index := slices.IndexFunc(current.reservations, func(entry reservation) bool { return entry.id == pod.Metadata.Labels[reservationLabel] })
		problem := warmMismatch(&pod, desired, rev, components)
		if index < 0 {
			problem = &warmProblem{Reason: "reservation-gone"}
		} else if current.reservations[index].baseStale {
			problem = &warmProblem{Reason: "base-changed"}
		} else if !sameRevisions(pod.Metadata.Annotations, desired.annotations[instanceRevisionAnnotation],
			desired.annotations[executionRevisionAnnotation], desired.annotations[settingsAnnotation]) {
			// A previous standby can be retained during rotation without
			// granting permission to bind a mismatched physical writer.
			problem = &warmProblem{Reason: "revision-mismatch"}
		} else if problem == nil || w.compatiblePrevious(&pod, problem, components) {
			problem = nil
			if fields := checkoutMismatch(&pod, current.reservations[index].staged); len(fields) > 0 {
				problem = &warmProblem{Reason: "checkout-mismatch", Detail: strings.Join(fields, ", ")}
			}
		}
		if problem != nil {
			fields := checkoutMismatch(&pod, desired)
			onlyFlexible := true
			for _, field := range fields {
				onlyFlexible = onlyFlexible && (field == "ssh-files" || field == "git-submodules")
			}
			if onlyFlexible {
				if problem.Reason == "checkout-mismatch" || problem.Reason == "revision-mismatch" {
					outcome = "incompatible"
				}
				if own == "" {
					own = warmMiss(problem)
				}
			}
			continue
		}
		if !podStatus(&pod).Ready {
			own = "the matching warm pod is still starting"
			continue
		}
		if err := beforeClaim(pod); err != nil {
			return nil, "", "", err
		}
		claimed, err := w.client.ClaimWorkspace(ctx, &pod, map[string]string{assignmentLabel: workspace}, launchAnnotations(call.Identity))
		if err == nil && claimed != nil {
			return claimed, "", "hit", nil
		}
		if errors.Is(err, leadership.ErrConflict) || (err == nil && claimed == nil) {
			own = "another launch claimed the warm pod"
			continue
		}
		pod, summary, err := w.recoverClaim(ctx, call.Principal, workspace, err)
		return pod, summary, "unavailable", err
	}
	if own != "" {
		summary = own
	}
	return nil, summary, outcome, nil
}

// A failed warm lookup or PATCH can leave an assignment that already landed.
// Only a successful empty recheck permits creating a cold Pod.
func (w *warmPool) recoverClaim(ctx context.Context, principal, workspace string, claimErr error) (*leadership.WorkspacePod, string, error) {
	pod, err := w.assigned(ctx, principal, workspace)
	if err != nil || pod != nil {
		return pod, "", err
	}
	return nil, "the warm claim failed (" + limitMessage(claimErr.Error()) + ")", nil
}

func (w *warmPool) tick(ctx context.Context) error {
	c := w.controller
	if time.Since(w.started) > inventoryTTL {
		selector := managedSelector + "," + instanceLabel + "=" + c.writers.serviceName + "," + poolLabel + ",!" + assignmentLabel
		pods, err := w.client.ListWorkspacePods(ctx, selector)
		if err != nil {
			return err
		}
		for _, pod := range pods {
			principal, name := pod.Metadata.Labels[principalLabel], pod.Metadata.Labels[poolLabel]
			_, claimed := pod.Metadata.Labels[assignmentLabel]
			if claimed || name == "" || pod.Metadata.DeletionTimestamp != nil || !c.writers.owns(&pod, principal) {
				continue
			}
			release, err := c.poolLocks.acquire(ctx, executionKey(principal, name))
			if err != nil {
				return err
			}
			if w.item(principal, name) == nil {
				err = w.client.DeleteWorkspace(ctx, &pod, true)
				if err == nil {
					w.report(&pod, "no-inventory-after-restart", "discarded")
				} else if !errors.Is(err, leadership.ErrConflict) {
					c.transition(&pod, "pool", "failed", "no-inventory-after-restart")
				}
			}
			release()
			if err != nil && !errors.Is(err, leadership.ErrConflict) {
				return err
			}
		}
	}
	w.mu.Lock()
	items := make([][2]string, 0, len(w.inventory))
	for _, item := range w.inventory {
		items = append(items, [2]string{item.principal, item.name})
	}
	w.mu.Unlock()
	for _, key := range items {
		release, err := c.poolLocks.acquire(ctx, executionKey(key[0], key[1]))
		if err != nil {
			return err
		}
		_, err = w.reconcile(ctx, w.item(key[0], key[1]))
		release()
		if err != nil {
			return err
		}
	}
	return nil
}

func warmMiss(problem *warmProblem) string {
	switch problem.Reason {
	case "checkout-mismatch":
		detail := strings.NewReplacer("ssh-files", "SSH files", "git-submodules", "submodule mounts", ", ", " and ").Replace(problem.Detail)
		return "the warm pod was built with other " + detail
	case "revision-mismatch":
		if problem.Detail == "built by an older controller" {
			return "the warm pod was " + problem.Detail
		}
		return "the warm pod was built before its " + problem.Detail
	default:
		description := discardReasons[problem.Reason]
		if description == "" {
			description = problem.Reason
		}
		if problem.Detail != "" {
			description += " (" + problem.Detail + ")"
		}
		return description
	}
}
