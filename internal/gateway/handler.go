package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
	"github.com/lerenn/paseo-kubepools/internal/parking"
)

const rolloutRetryHeader = "X-Paseo-Rollout-Retry"

var (
	mountEndpoint    = regexp.MustCompile(`^/v1/profiles/([a-z0-9-]{1,63})/mounts$`)
	instanceEndpoint = regexp.MustCompile(`^/v1/sandboxes/([^/?#]+)(/exec|/port-forward/[1-9][0-9]{0,4})?$`)
)

type MutationLeader interface {
	Accepting() bool
	EnterMutation(context.Context) (release func(), ok bool)
}

type BackendTransport interface {
	RoundTrip(context.Context, Route, string, string, io.Reader, string) (*http.Response, error)
}

type Gateway struct {
	policy   *Policy
	store    RouteStore
	storeDir os.FileInfo
	upstream BackendTransport
	leader   MutationLeader
	draining atomic.Bool
	openExec atomic.Int64
	locks    map[string]*workspaceLock
	lockMu   sync.Mutex
}

type workspaceLock struct {
	permit     chan struct{}
	references int
}

func NewGateway(policy *Policy, store RouteStore, upstream BackendTransport, leader MutationLeader) *Gateway {
	// An unavailable or replaced directory cannot prove the absence of a route.
	dir, _ := os.Lstat(store.Directory)
	return &Gateway{policy: policy, store: store, storeDir: dir, upstream: upstream, leader: leader, locks: make(map[string]*workspaceLock)}
}

func (g *Gateway) BeginDrain() {
	g.draining.Store(true)
}

func (g *Gateway) ready() bool {
	return !g.draining.Load() && (g.leader == nil || g.leader.Accepting())
}

type jsonObject map[string]json.RawMessage

type backendError struct {
	status  int
	message string
	retry   bool
}

func (e *backendError) Error() string { return e.message }

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.RequestURI()
	if strings.HasPrefix(path, "/v1/gateway/") {
		path = "/v1" + strings.TrimPrefix(path, "/v1/gateway")
	}
	if r.ProtoMajor == 2 && r.Method == http.MethodPost {
		if match := instanceEndpoint.FindStringSubmatch(path); match != nil && match[2] == "/exec" {
			// Track the ingress request through authorization, route resolution, and relay cleanup.
			g.openExec.Add(1)
			defer g.openExec.Add(-1)
		}
	}
	w.Header().Set(workspaceAPISupportedHeader, initialWorkspaceAPI)
	if r.Method == http.MethodGet && (path == "/healthz" || path == "/readyz" || r.URL.RequestURI() == "/v1/gateway/healthz") {
		isReady := g.ready()
		status := http.StatusOK
		if !isReady {
			status = http.StatusServiceUnavailable
			w.Header().Set(rolloutRetryHeader, "1")
		}
		sendJSON(w, status, map[string]any{"ok": isReady, "type": "gateway"})
		return
	}
	if levels := r.Header.Values(workspaceAPIHeader); len(levels) != 0 && (len(levels) != 1 || levels[0] != initialWorkspaceAPI) {
		sendJSON(w, http.StatusConflict, map[string]any{
			"error":      incompatible("Paseo plugin", strings.Join(levels, ", ")).Error(),
			"sandboxApi": map[string][]int{"supported": {2}},
		})
		return
	}
	w.Header().Set(workspaceAPIHeader, initialWorkspaceAPI)
	if r.Method == http.MethodGet && path == "/v1/exec-status" {
		if _, ok := g.policy.Authenticate(r.Header.Get("Authorization")); !ok {
			sendError(w, http.StatusUnauthorized, "Authentication required.")
			return
		}
		draining := g.draining.Load()
		sendJSON(w, http.StatusOK, map[string]any{
			"openExecStreams": g.openExec.Load(),
			"draining":        draining,
		})
		return
	}
	if !g.ready() {
		message := "Gateway is not the active leader."
		if g.draining.Load() {
			message = "Gateway is draining."
		}
		// Parking clients must reconcile the original operation, even during a rollout.
		reportError(w, &backendError{http.StatusServiceUnavailable, message, !strings.HasPrefix(path, "/v1/parking/")})
		return
	}
	principal, ok := g.policy.Authenticate(r.Header.Get("Authorization"))
	if !ok {
		sendError(w, http.StatusUnauthorized, "Authentication required.")
		return
	}

	availability := path == "/v1/parking/status" && r.Method == http.MethodPost && parkingHeader(r.Header, parking.AvailabilityHeader, "1")
	if availability || principal.parking != nil && strings.HasPrefix(path, "/v1/parking/") {
		g.serveParking(w, r, principal, path)
		return
	}
	release := func() {}
	if g.leader != nil {
		var entered bool
		release, entered = g.leader.EnterMutation(r.Context())
		if !entered {
			reportError(w, &backendError{http.StatusServiceUnavailable, "Gateway leadership is changing.", true})
			return
		}
		release = sync.OnceFunc(release)
		defer release()
	}

	var err error
	switch {
	case path == "/v1/pods" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		err = g.listPods(w, r, principal)
	case path == "/v1/profiles" && r.Method == http.MethodGet:
		err = g.listPools(w, r, principal)
	case path == "/v1/warm-pool" && r.Method == http.MethodPut:
		err = g.warmPool(w, r, principal)
	default:
		if match := mountEndpoint.FindStringSubmatch(path); match != nil && (r.Method == http.MethodGet || r.Method == http.MethodPut) {
			err = g.poolMounts(w, r, principal, match[1])
		} else {
			err = g.instance(w, r, principal, path, release)
		}
	}
	if err != nil {
		reportError(w, err)
	}
}

func (g *Gateway) listPools(w http.ResponseWriter, r *http.Request, principal Principal) error {
	type discovery struct {
		backend string
		pools   []jsonObject
		err     error
	}
	queries := make(map[string]Route)
	for _, alias := range principal.aliases {
		route := principal.routes[alias]
		if _, ok := queries[route.Backend]; !ok {
			queries[route.Backend] = route
		}
	}
	results := make(chan discovery, len(queries))
	for _, route := range queries {
		go func(route Route) {
			pools, err := g.authorizedPools(r.Context(), route)
			results <- discovery{route.Backend, pools, err}
		}(route)
	}
	discovered := make(map[string][]jsonObject)
	var handoff, skew error
	for range queries {
		result := <-results
		if result.err == nil {
			discovered[result.backend] = result.pools
			continue
		}
		var backend *backendError
		if errors.As(result.err, &backend) {
			if backend.retry {
				handoff = backend
			} else if backend.status == http.StatusBadGateway {
				skew = backend
			}
		}
	}
	if len(discovered) == 0 {
		switch {
		case handoff != nil:
			return handoff
		case skew != nil:
			return skew
		default:
			return fmt.Errorf("controller discovery failed")
		}
	}
	pools := make([]jsonObject, 0)
	for _, alias := range principal.aliases {
		route := principal.routes[alias]
		if pool := listed(discovered[route.Backend], route); pool != nil {
			pool["id"] = quoted(route.Alias)
			pool["controller"] = quoted(route.Backend)
			delete(pool, "clusterDisplayName")
			if route.ClusterDisplayName != nil {
				pool["clusterDisplayName"] = quoted(*route.ClusterDisplayName)
			}
			pools = append(pools, pool)
		}
	}
	sendJSON(w, http.StatusOK, map[string][]jsonObject{"profiles": pools})
	return nil
}

func (g *Gateway) poolMounts(w http.ResponseWriter, r *http.Request, principal Principal, alias string) error {
	route, ok := principal.Route(alias)
	if ok && !(r.Method == http.MethodPut && route.Privileged) {
		pools, err := g.authorizedPools(r.Context(), route)
		if err != nil {
			return err
		}
		ok = listed(pools, route) != nil
	} else {
		ok = false
	}
	if !ok {
		sendError(w, http.StatusForbidden, "Pool is unavailable for this credential.")
		return nil
	}
	var data jsonObject
	if r.Method == http.MethodPut {
		input, _ := requestJSON(w, r, 4096)
		id, foundID := stringField(input, "id")
		revision, foundRevision := stringField(input, "revision")
		_, foundEnabled := boolField(input, "enabled")
		if !foundID || !identifier.MatchString(id) || !foundRevision || !tokenHash.MatchString(revision) || !foundEnabled {
			sendError(w, http.StatusBadRequest, "Choose an approved optional mount.")
			return nil
		}
		data = keep(input, "id", "enabled", "revision")
	}
	status, result, err := g.backendJSON(r.Context(), route, r.Method, "/v1/profiles/"+route.Pool+"/mounts", data)
	if err != nil {
		return err
	}
	sendJSON(w, status, result)
	return nil
}

func (g *Gateway) warmPool(w http.ResponseWriter, r *http.Request, principal Principal) error {
	// A surge publish can carry up to 128 complete checkout mount plans.
	input, err := requestJSON(w, r, 5*1024*1024)
	if err != nil {
		sendError(w, http.StatusBadRequest, "Expected a warm pool JSON object.")
		return nil
	}
	alias, _ := stringField(input, "profile")
	route, ok := principal.Route(alias)
	if !ok {
		sendError(w, http.StatusForbidden, "Warm pool is unavailable for this credential.")
		return nil
	}
	data := keep(input, "reservations", "credentialRevision", "ssh", "standbyTarget")
	data["profile"] = quoted(route.Pool)
	status, result, err := g.backendJSON(r.Context(), route, r.Method, "/v1/warm-pool", data)
	if err != nil {
		return err
	}
	sendJSON(w, status, result)
	return nil
}

func (g *Gateway) instance(w http.ResponseWriter, r *http.Request, principal Principal, path string, release func()) error {
	match := instanceEndpoint.FindStringSubmatch(path)
	if match == nil || len(match[1]) > 2400 {
		sendError(w, http.StatusNotFound, "Unknown endpoint.")
		return nil
	}
	workspace, err := url.PathUnescape(match[1])
	stream := match[2] != ""
	if err != nil || workspace == "" || !utf8.ValidString(workspace) || len(utf16.Encode([]rune(workspace))) > 200 ||
		strings.ContainsRune(workspace, 0) || (stream && r.Method != http.MethodPost) ||
		(!stream && r.Method != http.MethodPut && r.Method != http.MethodGet && r.Method != http.MethodDelete) {
		sendError(w, http.StatusNotFound, "Unknown endpoint.")
		return nil
	}
	if stream && r.ProtoMajor != 2 {
		sendError(w, http.StatusHTTPVersionNotSupported, "Workspace streaming requires HTTP/2.")
		return nil
	}

	var input jsonObject
	var desired Route
	creating := r.Method == http.MethodPut
	if creating {
		input, err = requestJSON(w, r, 32768)
		if err != nil || input == nil {
			sendError(w, http.StatusBadRequest, "Invalid workspace request.")
			return nil
		}
		pool, _ := stringField(input, "profile")
		var ok bool
		desired, ok = principal.Route(pool)
		if !ok {
			sendError(w, http.StatusForbidden, "Pool is unavailable for this credential.")
			return nil
		}
		if _, exists := input["privileged"]; exists {
			privileged, valid := boolField(input, "privileged")
			if !valid || privileged != desired.Privileged {
				sendError(w, http.StatusConflict, "Pool privilege changed.")
				return nil
			}
		}
	}

	launchID, _ := stringField(input, "launchId")
	identity := (lifecycle.Identity{WorkspaceKey: lifecycle.WorkspaceKey(workspace), LaunchID: launchID}).Sanitized()
	key := WorkspaceKey(principal.Name, workspace)
	unlock, err := g.lockWorkspace(r.Context(), key)
	if err != nil {
		return err
	}
	defer unlock()
	var route Route
	record, err := g.store.Load(key)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		var ok bool
		route, ok = principal.Route(record.Alias)
		if !ok || route.Record != record {
			sendError(w, http.StatusForbidden, "Access to the workspace route is unavailable.")
			return nil
		}
		pools, err := g.authorizedPools(r.Context(), route)
		if err != nil {
			return err
		}
		if listed(pools, route) == nil {
			sendError(w, http.StatusForbidden, "Access to the pool is unavailable.")
			return nil
		}
	}
	if creating && desired.Record != route.Record {
		pools, err := g.authorizedPools(r.Context(), desired)
		if err != nil {
			return err
		}
		if listed(pools, desired) == nil {
			sendError(w, http.StatusForbidden, "Access to the requested pool is unavailable.")
			return nil
		}
		if route.Alias != "" {
			status, current, err := g.backendJSON(r.Context(), route, http.MethodGet, WorkspacePath(key, route.Alias), nil)
			if err != nil {
				return err
			}
			if status != http.StatusOK || string(current["sandbox"]) != "null" {
				sendError(w, http.StatusConflict, "Stop the existing workspace before changing its pool.")
				return nil
			}
		}
		if err := g.store.Save(key, desired.Record); err != nil {
			return err
		}
		route = desired
		lifecycle.Write(lifecycle.Record{Identity: identity, Component: "gateway", Phase: "route", Outcome: "assigned"})
	}

	if route.Alias == "" {
		switch {
		case stream:
			sendError(w, http.StatusConflict, "Sandbox is not ready.") // Legacy launcher retry signal.
		case r.Method == http.MethodDelete:
			sendJSON(w, http.StatusAccepted, jsonObject{"sandbox": json.RawMessage("null")})
		default:
			sendJSON(w, http.StatusOK, jsonObject{"sandbox": json.RawMessage("null")})
		}
		return nil
	}

	backendPath := WorkspacePath(key, route.Alias)
	if stream {
		if !matchesHeader(r.Header, "X-Paseo-Sandbox-Profile", route.Alias) ||
			!matchesHeader(r.Header, "X-Paseo-Sandbox-Privileged", fmt.Sprint(route.Privileged)) {
			sendError(w, http.StatusConflict, "Pool changed. Reopen the session in Paseo.")
			return nil
		}
		return g.stream(w, r, route, backendPath+match[2], identity, func() {
			unlock()
			release()
		})
	}
	var data jsonObject
	if creating {
		if enrolled, ok := principal.parking[workspace]; ok && enrolled.Record == route.Record {
			// Mark only the independently routed PUT. Inbound headers and body
			// fields are never forwarded as enrollment evidence.
			route.parkingTarget = strings.TrimPrefix(backendPath, "/v1/sandboxes/")
		}
		data = keep(input, "root", "gitDir", "git", "ssh")
		data["profile"] = quoted(route.Pool)
		data["privileged"] = json.RawMessage(fmt.Sprint(route.Privileged))
		if _, ok := stringField(input, "credentialRevision"); ok {
			data["credentialRevision"] = input["credentialRevision"]
		}
	}
	status, result, err := g.backendJSON(lifecycle.WithIdentity(r.Context(), identity), route, r.Method, backendPath, data)
	if err != nil {
		return err
	}
	if status >= 200 && status < 300 && len(result["sandbox"]) != 0 && string(result["sandbox"]) != "null" {
		var instance jsonObject
		if err := json.Unmarshal(result["sandbox"], &instance); err != nil {
			return err
		}
		if pool, ok := stringField(instance, "profile"); !ok || pool != route.Pool {
			return fmt.Errorf("controller pool mismatch")
		}
		instance["profile"] = quoted(route.Alias)
		result["sandbox"], err = json.Marshal(instance)
		if err != nil {
			return err
		}
	}
	sendJSON(w, status, result)
	return nil
}

func (g *Gateway) stream(w http.ResponseWriter, r *http.Request, route Route, path string, identity lifecycle.Identity, attached func()) error {
	phase := "port-forward"
	if strings.HasSuffix(path, "/exec") {
		phase = "exec"
		identity.ExecID = lifecycle.NewExecID()
	}
	started := time.Now()
	outcome, reason := "failed", "transport"
	defer func() {
		if r.Context().Err() != nil {
			outcome, reason = "failed", "disconnected"
		}
		elapsed := time.Since(started).Milliseconds()
		lifecycle.Write(lifecycle.Record{Identity: identity, Component: "gateway", Phase: phase, Outcome: outcome, Reason: reason, ElapsedMS: &elapsed})
	}()
	lifecycle.Write(lifecycle.Record{Identity: identity, Component: "gateway", Phase: phase, Outcome: "start"})
	resp, err := g.upstream.RoundTrip(lifecycle.WithIdentity(r.Context(), identity), route, http.MethodPost, path, r.Body, "application/octet-stream")
	if err != nil {
		return &backendError{http.StatusServiceUnavailable, "Controller stream unavailable.", false}
	}
	defer resp.Body.Close()
	if !controllerSupportsAPI(resp) {
		reason = "protocol"
		return responseVersionError(route, resp)
	}
	identity = lifecycle.ExecResponse(resp.Header, identity)
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(rolloutRetryHeader) == "1" {
		w.Header().Set(rolloutRetryHeader, "1")
	}
	w.WriteHeader(resp.StatusCode)
	flusher := http.NewResponseController(w)
	if err := flusher.Flush(); err != nil {
		reason = "disconnected"
		panic(http.ErrAbortHandler)
	}
	attached()
	if _, err := io.Copy(flushingWriter{w, flusher}, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
	if resp.StatusCode == http.StatusOK {
		outcome, reason = "end", "complete"
	} else {
		reason = "rejected"
	}
	return nil
}

type flushingWriter struct {
	writer     io.Writer
	controller *http.ResponseController
}

func (w flushingWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}

func (g *Gateway) lockWorkspace(ctx context.Context, key string) (func(), error) {
	g.lockMu.Lock()
	lock := g.locks[key]
	if lock == nil {
		lock = &workspaceLock{permit: make(chan struct{}, 1)}
		g.locks[key] = lock
	}
	lock.references++
	g.lockMu.Unlock()
	drop := func() {
		g.lockMu.Lock()
		defer g.lockMu.Unlock()
		lock.references--
		if lock.references == 0 {
			delete(g.locks, key)
		}
	}
	select {
	case lock.permit <- struct{}{}:
		return sync.OnceFunc(func() { <-lock.permit; drop() }), nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

func (g *Gateway) authorizedPools(ctx context.Context, route Route) ([]jsonObject, error) {
	status, result, err := g.backendJSON(ctx, route, http.MethodGet, "/v1/profiles", nil)
	var transport *transportError
	if errors.As(err, &transport) {
		return nil, &backendError{http.StatusServiceUnavailable, "Controller is temporarily unavailable.", true}
	}
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, nil
	}
	if status == http.StatusConflict && unsupported(result) {
		if message, ok := stringField(result, "error"); ok {
			return nil, &backendError{http.StatusBadGateway, message, false}
		}
	}
	var pools []jsonObject
	if status != http.StatusOK || json.Unmarshal(result["profiles"], &pools) != nil || pools == nil {
		return nil, fmt.Errorf("invalid controller pool response")
	}
	return pools, nil
}

func listed(pools []jsonObject, route Route) jsonObject {
	for _, pool := range pools {
		id, ok := stringField(pool, "id")
		privileged, valid := boolField(pool, "privileged")
		_, labeled := stringField(pool, "label")
		if ok && valid && labeled && id == route.Pool && privileged == route.Privileged {
			return keepAll(pool)
		}
	}
	return nil
}

type transportError struct{ error }

func (g *Gateway) backendJSON(ctx context.Context, route Route, method, path string, data jsonObject) (int, jsonObject, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var body io.Reader
	var contentType string
	if data != nil {
		encoded, err := json.Marshal(data)
		if err != nil {
			return 0, nil, err
		}
		body, contentType = bytes.NewReader(encoded), "application/json"
	}
	resp, err := g.upstream.RoundTrip(ctx, route, method, path, body, contentType)
	if err != nil {
		return 0, nil, &transportError{err}
	}
	defer resp.Body.Close()
	var result jsonObject
	if err := readJSON(resp.Body, 256*1024, &result); err != nil {
		return 0, nil, err
	}
	if !controllerSupportsAPI(resp) {
		return 0, nil, responseVersionError(route, resp)
	}
	if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(rolloutRetryHeader) == "1" {
		message, ok := stringField(result, "error")
		if !ok {
			message = "Controller leadership is changing."
		}
		return 0, nil, &backendError{http.StatusServiceUnavailable, message, true}
	}
	return resp.StatusCode, result, nil
}

func unsupported(data jsonObject) bool {
	var api map[string]json.RawMessage
	return json.Unmarshal(data["sandboxApi"], &api) == nil && bytes.HasPrefix(api["supported"], []byte("["))
}

func responseVersionError(route Route, resp *http.Response) error {
	version := resp.Header.Get(workspaceAPISupportedHeader)
	echoed := resp.Header.Get(workspaceAPIHeader)
	if resp.StatusCode != http.StatusConflict && echoed != "" && echoed != initialWorkspaceAPI {
		version = echoed
	}
	return incompatible("controller for backend "+route.Backend, version)
}

func incompatible(peer, version string) *backendError {
	return &backendError{http.StatusBadGateway,
		fmt.Sprintf("The %s speaks workspace API %s, but this Gateway supports 2. Upgrade the Gateway, every backend and the Paseo plugin to the same release.", peer, version), false}
}

func requestJSON(w http.ResponseWriter, r *http.Request, max int64) (jsonObject, error) {
	controller := http.NewResponseController(w)
	if controller.SetReadDeadline(time.Now().Add(30*time.Second)) == nil {
		defer controller.SetReadDeadline(time.Time{})
	}
	var result jsonObject
	err := readJSON(r.Body, max, &result)
	return result, err
}

func readJSON(reader io.Reader, max int64, result any) error {
	data, err := io.ReadAll(io.LimitReader(reader, max+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > max {
		return fmt.Errorf("JSON body exceeded its limit")
	}
	return json.Unmarshal(data, result)
}

func stringField(data jsonObject, key string) (string, bool) {
	var v *string
	if json.Unmarshal(data[key], &v) != nil || v == nil {
		return "", false
	}
	return *v, true
}

func boolField(data jsonObject, key string) (bool, bool) {
	var v *bool
	if json.Unmarshal(data[key], &v) != nil || v == nil {
		return false, false
	}
	return *v, true
}

func matchesHeader(headers http.Header, name, expected string) bool {
	values := headers.Values(name)
	return len(values) == 0 || (len(values) == 1 && values[0] == expected)
}

func quoted(value string) json.RawMessage {
	return json.RawMessage(jsJSONString(value))
}

func keep(input jsonObject, keys ...string) jsonObject {
	result := make(jsonObject, len(keys))
	for _, key := range keys {
		if value, ok := input[key]; ok {
			result[key] = value
		}
	}
	return result
}

func keepAll(input jsonObject) jsonObject {
	result := make(jsonObject, len(input))
	for key, value := range input {
		result[key] = value
	}
	return result
}

func reportError(w http.ResponseWriter, err error) {
	var backend *backendError
	if errors.As(err, &backend) {
		if backend.retry {
			w.Header().Set(rolloutRetryHeader, "1")
		}
		sendError(w, backend.status, backend.message)
		return
	}
	sendError(w, http.StatusServiceUnavailable, "Workspace gateway operation failed. Check backend and storage availability.")
}

func sendError(w http.ResponseWriter, status int, message string) {
	sendJSON(w, status, map[string]string{"error": message})
}

func sendJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
