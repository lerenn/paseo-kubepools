// Package backend serves the Sandbox API between a Gateway and its controller.
package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/lifecycle"
)

const (
	apiHeader       = "X-Paseo-Sandbox-Api"
	supportedHeader = "X-Paseo-Sandbox-Api-Supported"
	retryHeader     = "X-Paseo-Rollout-Retry"
)

type Principal struct {
	GatewayIdentity string   `json:"gatewayIdentity"`
	TokenSHA256     string   `json:"tokenSha256"`
	Profiles        []string `json:"profiles"`
	MountEditors    []string `json:"mountEditors"`
}

type credentials struct {
	Principal
	digest []byte
}

type Handler struct {
	principals  map[string]credentials
	allowDirect bool
	leader      Leader
	operations  Operations
	parking     ParkingBackend
}

type Leader interface {
	Accepting() bool
	EnterMutation(context.Context) (release func(), ok bool)
}

type Request struct {
	enrolled  bool
	Principal string
	Workspace string
	Profile   string
	Body      map[string]json.RawMessage
	Identity  lifecycle.Identity
	PodPort   string
}

type Operations interface {
	Pods(context.Context, Request) (any, error)
	Profiles(context.Context, Request) (any, error)
	Mounts(context.Context, Request) (any, error)
	SetMounts(context.Context, Request) (any, error)
	PublishPool(context.Context, Request) (any, error)
	Status(context.Context, Request) (any, error)
	Launch(context.Context, Request) (any, error)
	Stop(context.Context, Request) (any, error)
	// Exec calls releaseAdmission after validating the pod and registering the active
	// stream. It only returns errors before writing a stream response.
	Exec(http.ResponseWriter, *http.Request, Request, func()) error
	PortForward(http.ResponseWriter, *http.Request, Request, func()) error
}

type Refusal struct {
	Status  int
	Message string
	Retry   bool
	Extra   map[string]any
}

func (e *Refusal) Error() string { return e.Message }

var (
	principalName   = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
	gatewayIdentity = regexp.MustCompile(`^[a-z0-9-]+(?:\.[a-z0-9-]+)+$`)
	tokenHash       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	token           = regexp.MustCompile(`^Bearer ([A-Za-z0-9_-]{43,256})$`)
	profileMounts   = regexp.MustCompile(`^/v1/profiles/([a-z0-9-]{1,63})/mounts$`)
	sandboxPath     = regexp.MustCompile(`^/v1/sandboxes/([^/?#]+)(/exec|/port-forward/([1-9][0-9]{0,4}))?$`)
)

func New(principals map[string]Principal, allowDirect bool, leader Leader, operations Operations) (*Handler, error) {
	if len(principals) == 0 || operations == nil {
		return nil, errors.New("controller principals and operations are required")
	}
	h := &Handler{principals: make(map[string]credentials), allowDirect: allowDirect, leader: leader, operations: operations}
	seen := make(map[string]bool)
	for name, grant := range principals {
		if !principalName.MatchString(name) || len(grant.Profiles) == 0 ||
			(grant.GatewayIdentity != "" && !gatewayIdentity.MatchString(grant.GatewayIdentity)) ||
			(grant.GatewayIdentity == "" && grant.TokenSHA256 == "") {
			return nil, errors.New("invalid controller principal")
		}
		var digest []byte
		if grant.TokenSHA256 != "" {
			if !allowDirect || !tokenHash.MatchString(grant.TokenSHA256) || seen[grant.TokenSHA256] {
				return nil, errors.New("invalid or duplicate direct migration token")
			}
			seen[grant.TokenSHA256] = true
			digest, _ = hex.DecodeString(grant.TokenSHA256)
		}
		for _, profile := range grant.MountEditors {
			if !slices.Contains(grant.Profiles, profile) {
				return nil, errors.New("mount editor profile must also be granted to the principal")
			}
		}
		h.principals[name] = credentials{Principal: grant, digest: digest}
	}
	return h, nil
}

func verifiedGateway(state *tls.ConnectionState, identity string) bool {
	if state == nil || len(state.VerifiedChains) == 0 || identity == "" {
		return false
	}
	for _, chain := range state.VerifiedChains {
		if len(chain) > 0 && slices.ContainsFunc(chain[0].DNSNames, func(name string) bool {
			return strings.EqualFold(name, identity)
		}) {
			return true
		}
	}
	return false
}

func (h *Handler) authenticate(r *http.Request) string {
	if asserted := r.Header.Values("X-Paseo-Backend-Principal"); len(asserted) != 0 {
		if len(asserted) == 1 && verifiedGateway(r.TLS, h.principals[asserted[0]].GatewayIdentity) {
			return asserted[0]
		}
		return ""
	}
	if !h.allowDirect {
		return ""
	}
	authorization := r.Header.Values("Authorization")
	if len(authorization) != 1 {
		return ""
	}
	match := token.FindStringSubmatch(authorization[0])
	if match == nil {
		return ""
	}
	digest := sha256.Sum256([]byte(match[1]))
	var found string
	for name, principal := range h.principals {
		if subtle.ConstantTimeCompare(digest[:], principal.digest) == 1 {
			found = name
		}
	}
	return found
}

func (h *Handler) ready() bool {
	return h.leader == nil || h.leader.Accepting()
}

func sendJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func reject(w http.ResponseWriter, status int, message string) {
	sendJSON(w, status, map[string]string{"error": message})
}

func retry(w http.ResponseWriter, message string) {
	w.Header().Set(retryHeader, "1")
	reject(w, http.StatusServiceUnavailable, message)
}

func report(w http.ResponseWriter, err error) {
	var refusal *Refusal
	if errors.As(err, &refusal) {
		if refusal.Retry {
			w.Header().Set(retryHeader, "1")
		}
		if len(refusal.Extra) != 0 {
			body := refusal.Extra
			body["error"] = refusal.Message
			sendJSON(w, refusal.Status, body)
		} else {
			reject(w, refusal.Status, refusal.Message)
		}
		return
	}
	var kubeError *leadership.APIError
	if errors.As(err, &kubeError) {
		if kubeError.AuthorizationDenied {
			reject(w, http.StatusForbidden, "The controller lacks Kubernetes permission to manage sandbox pods. Ask the cluster administrator to check its Role and RoleBinding.")
			return
		}
		if kubeError.Status == 403 || kubeError.Status == 422 {
			reject(w, kubeError.Status, "Kubernetes rejected the sandbox pod request. Ask the cluster administrator to check admission policy, the pod configuration and controller permissions.")
			return
		}
	}
	reject(w, http.StatusServiceUnavailable, "Sandbox operation failed. Check controller permissions and cluster availability.")
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		path += "?" + r.URL.RawQuery
	}
	w.Header().Set(supportedHeader, "2")
	if r.Method == http.MethodGet && (path == "/healthz" || path == "/readyz") {
		ok := path == "/healthz" || h.ready()
		status := http.StatusOK
		if !ok {
			status = http.StatusServiceUnavailable
		}
		sendJSON(w, status, map[string]any{"ok": ok, "type": "controller"})
		return
	}
	if versions := r.Header.Values(apiHeader); len(versions) != 0 && (len(versions) != 1 || versions[0] != "2") {
		sendJSON(w, http.StatusConflict, map[string]any{
			"error": "The Gateway speaks sandbox API " + strings.Join(versions, ", ") +
				", but this controller supports 2. Upgrade the Gateway, every backend and the Paseo plugin to the same release.",
			"sandboxApi": map[string][]int{"supported": {2}},
		})
		return
	}
	w.Header().Set(apiHeader, "2")
	principal := h.authenticate(r)
	if principal == "" {
		reject(w, http.StatusUnauthorized, "Authentication required.")
		return
	}
	if h.parking != nil && strings.HasPrefix(path, "/v1/parking/") {
		h.serveParking(w, r, principal, path)
		return
	}
	if !h.ready() {
		retry(w, "Controller is not the active leader.")
		return
	}
	releaseAdmission := func() {}
	if h.leader != nil {
		release, ok := h.leader.EnterMutation(r.Context())
		if !ok {
			retry(w, "Controller is not the active leader.")
			return
		}
		releaseAdmission = sync.OnceFunc(release)
		defer releaseAdmission()
	}
	request := Request{Principal: principal}
	operation, code, exec := h.route(r.Method, path, &request)
	if operation == nil && !exec {
		reject(w, http.StatusNotFound, "Unknown endpoint.")
		return
	}
	viaGateway := verifiedGateway(r.TLS, h.principals[principal].GatewayIdentity)
	if request.Workspace != "" {
		if viaGateway {
			request.Identity = lifecycle.Incoming(r.Header)
			if values := r.Header.Values("X-Paseo-Parking-Target"); r.Method == http.MethodPut && len(values) == 1 && values[0] == request.Workspace && mappedWorkspace.MatchString(request.Workspace) && len(r.Header.Values("X-Paseo-Backend-Principal")) == 1 && len(r.Header.Values("Authorization")) == 0 && r.Header.Get(apiHeader) == "2" {
				request.enrolled = true
			}
		}
		if request.Identity.WorkspaceKey == "" {
			request.Identity.WorkspaceKey = lifecycle.WorkspaceKey(request.Workspace)
		}
	}
	if exec {
		if r.ProtoMajor != 2 {
			reject(w, http.StatusHTTPVersionNotSupported, "Sandbox streaming requires HTTP/2.")
			return
		}
		operation := h.operations.Exec
		if request.PodPort != "" {
			operation = h.operations.PortForward
		}
		if err := operation(w, r, request, releaseAdmission); err != nil {
			report(w, err)
		}
		return
	}
	if r.Method == http.MethodPut {
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Now().Add(30 * time.Second))
		var limit int64 = 32768
		if path == "/v1/warm-pool" {
			// A surge publish can carry up to 128 complete checkout mount plans.
			limit = 5 * 1024 * 1024
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		_ = controller.SetReadDeadline(time.Time{})
		if err != nil || json.Unmarshal(body, &request.Body) != nil || request.Body == nil {
			message := "Invalid shared-worktree request. Check the profile's volume paths."
			if request.Workspace == "" {
				message = "Invalid mount request."
				if path == "/v1/warm-pool" {
					message = "Expected a JSON object."
				}
			}
			reject(w, http.StatusBadRequest, message)
			return
		}
		if request.Workspace != "" && !viaGateway {
			var launchID string
			if json.Unmarshal(request.Body["launchId"], &launchID) == nil {
				request.Identity.LaunchID = (lifecycle.Identity{LaunchID: launchID}).Sanitized().LaunchID
			}
		}
		if path == "/v1/warm-pool" || request.Workspace != "" {
			if value := request.Body["profile"]; len(bytes.TrimSpace(value)) != 0 {
				_ = json.Unmarshal(value, &request.Profile)
			}
		}
	}
	if request.Profile != "" || r.Method == http.MethodPut && (path == "/v1/warm-pool" || request.Workspace != "") {
		if !slices.Contains(h.principals[principal].Profiles, request.Profile) {
			message := "Profile is unavailable for this credential."
			if path == "/v1/warm-pool" {
				message = "Warm pool is unavailable for this credential."
			}
			reject(w, http.StatusForbidden, message)
			return
		}
	}
	value, err := operation(r.Context(), request)
	if err != nil {
		report(w, err)
		return
	}
	sendJSON(w, code, value)
}

type operation func(context.Context, Request) (any, error)

func (h *Handler) route(method, path string, request *Request) (operation, int, bool) {
	switch {
	case method == http.MethodGet && path == "/v1/pods":
		return h.operations.Pods, http.StatusOK, false
	case method == http.MethodGet && path == "/v1/profiles":
		return h.operations.Profiles, http.StatusOK, false
	case method == http.MethodPut && path == "/v1/warm-pool":
		return h.operations.PublishPool, http.StatusOK, false
	}
	if match := profileMounts.FindStringSubmatch(path); match != nil {
		request.Profile = match[1]
		switch method {
		case http.MethodGet:
			return h.operations.Mounts, http.StatusOK, false
		case http.MethodPut:
			return h.operations.SetMounts, http.StatusOK, false
		}
	}
	if match := sandboxPath.FindStringSubmatch(path); match != nil {
		workspace, err := url.PathUnescape(match[1])
		if err != nil || len(match[1]) > 2400 || workspace == "" || !utf8.ValidString(workspace) || strings.ContainsRune(workspace, 0) || len(utf16.Encode([]rune(workspace))) > 200 {
			return nil, 0, false
		}
		request.Workspace = workspace
		if match[2] != "" {
			request.PodPort = match[3]
			return nil, 0, method == http.MethodPost
		}
		switch method {
		case http.MethodGet:
			return h.operations.Status, http.StatusOK, false
		case http.MethodPut:
			return h.operations.Launch, http.StatusOK, false
		case http.MethodDelete:
			return h.operations.Stop, http.StatusAccepted, false
		}
	}
	return nil, 0, false
}
