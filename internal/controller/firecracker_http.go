package controller

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/execstream"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

var firecrackerGuestPath = regexp.MustCompile(`^/v1/guests/([a-zA-Z0-9][a-zA-Z0-9_-]{0,62})(/ssh)?$`)

type firecrackerAPIClient interface {
	firecrackerJobs
	firecrackerLeaseClient
	ReviewFirecrackerToken(context.Context, string) (leadership.PodIdentity, error)
}

type firecrackerAPI struct {
	controller *Controller
	client     firecrackerAPIClient
}

func (api firecrackerAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	guest := firecrackerGuestPath.FindStringSubmatch(r.URL.EscapedPath())
	if guest == nil {
		reject(w, http.StatusNotFound, "Unknown Firecracker endpoint.")
		return
	}
	ssh := guest[2] != ""
	allowed := "PUT, GET, PATCH, DELETE"
	if ssh {
		allowed = "POST"
	}
	if (ssh && r.Method != http.MethodPost) ||
		(!ssh && r.Method != http.MethodPut && r.Method != http.MethodGet && r.Method != http.MethodPatch && r.Method != http.MethodDelete) {
		w.Header().Set("Allow", allowed)
		reject(w, http.StatusMethodNotAllowed, "Unsupported Firecracker operation.")
		return
	}

	c := api.controller
	if c.leader != nil && !c.leader.Accepting() {
		retry(w, "Controller is not the active leader.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		reject(w, http.StatusUnauthorized, "A pod-bound token is required.")
		return
	}
	token, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok || token == "" || len(token) > 8192 {
		reject(w, http.StatusUnauthorized, "A pod-bound token is required.")
		return
	}
	identity, err := api.client.ReviewFirecrackerToken(ctx, token)
	if err != nil {
		report(w, err)
		return
	}
	if identity.UID == "" {
		reject(w, http.StatusUnauthorized, "Invalid workspace token.")
		return
	}
	workspace, err := c.client.GetSandbox(ctx, identity.Name)
	if err != nil {
		report(w, err)
		return
	}
	if workspace == nil || workspace.Metadata.UID != identity.UID || workspace.Metadata.DeletionTimestamp != nil ||
		slotWorkspace(workspace) == "" || !c.writers.owns(workspace, workspace.Metadata.Labels[principalLabel]) {
		reject(w, http.StatusForbidden, "Workspace is unavailable.")
		return
	}
	profile, ok := c.profile(workspace.Metadata.Labels[principalLabel], workspace.Metadata.Annotations[profileAnnotation])
	if !ok || profile.firecrackerImage == "" {
		reject(w, http.StatusForbidden, "Firecracker is unavailable in this workspace.")
		return
	}
	leased := c.leader != nil && r.Method == http.MethodPut && r.Header.Get(firecrackerLeaseHeader) == "1"
	if r.Method == http.MethodPatch {
		if c.leader == nil {
			reject(w, http.StatusServiceUnavailable, "Firecracker leases require controller leadership.")
			return
		}
		release, ok := c.leader.EnterMutation(ctx)
		if !ok {
			retry(w, "Controller is not the active leader.")
			return
		}
		defer release()
	}
	config := podspec.Profile{FirecrackerImage: profile.firecrackerImage}
	if r.Method == http.MethodPut {
		size, err := strconv.ParseInt(r.Header.Get("X-Paseo-Disk-Size"), 10, 64)
		if err != nil || size <= 0 || size > 8<<30 {
			reject(w, http.StatusBadRequest, "Invalid guest disk size.")
			return
		}
		job, err := launchFirecrackerJob(ctx, api.client, c.opener, config, workspace, guest[1], size, http.MaxBytesReader(w, r.Body, (8<<30)+(64<<20)), leased, c.leader)
		if errors.Is(err, leadership.ErrConflict) {
			reject(w, http.StatusConflict, "Guest already has a Firecracker Job.")
			return
		}
		if err != nil {
			report(w, err)
			return
		}
		sendJSON(w, http.StatusCreated, firecrackerJobResponse(job, c.leader != nil))
		return
	}
	job, err := api.client.GetFirecrackerJob(ctx, podspec.FirecrackerJobName(identity.UID, guest[1]))
	if err != nil {
		report(w, err)
		return
	}
	if job == nil && r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if job == nil || !slices.ContainsFunc(job.Metadata.Owners, func(owner leadership.Owner) bool {
		return owner.Kind == "Pod" && owner.Name == identity.Name && owner.UID == identity.UID
	}) {
		reject(w, http.StatusNotFound, "Guest Job was not found.")
		return
	}
	if r.Method != http.MethodDelete && (job.Finished() || job.Metadata.DeletionTimestamp != nil) {
		reject(w, http.StatusNotFound, "Guest Job has ended.")
		return
	}
	if r.Method == http.MethodPatch {
		expiry, err := firecrackerExpiry(job)
		if err != nil {
			report(w, err)
			return
		}
		now := time.Now()
		if !expiry.IsZero() && !now.Before(expiry) {
			reject(w, http.StatusGone, "Firecracker lease expired. Start a new guest.")
			return
		}
		renewed, err := api.client.RenewFirecrackerJob(ctx, job, firecrackerLeaseLabel, firecrackerExpiryAnnotation, now.Add(firecrackerLeaseDuration).UTC().Format(time.RFC3339Nano))
		if errors.Is(err, leadership.ErrConflict) {
			reject(w, http.StatusConflict, "Guest Job changed during renewal. Retry.")
			return
		}
		if err != nil {
			report(w, err)
			return
		}
		if renewed == nil {
			reject(w, http.StatusNotFound, "Guest Job was not found.")
			return
		}
		sendJSON(w, http.StatusOK, firecrackerJobResponse(renewed, true))
		return
	}
	if ssh {
		api.connectSSH(ctx, w, r, job)
		return
	}
	if r.Method == http.MethodGet {
		sendJSON(w, http.StatusOK, firecrackerJobResponse(job, c.leader != nil))
		return
	}
	if err := api.client.DeleteFirecrackerJob(ctx, job); err != nil {
		report(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api firecrackerAPI) connectSSH(ctx context.Context, w http.ResponseWriter, r *http.Request, job *leadership.FirecrackerJob) {
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	worker, err := waitFirecrackerWorker(lookup, api.client, job)
	if err != nil {
		reject(w, http.StatusServiceUnavailable, "Firecracker worker is unavailable.")
		return
	}
	response := http.NewResponseController(w)
	if r.ProtoMajor == 1 {
		if err := response.EnableFullDuplex(); err != nil {
			report(w, err)
			return
		}
	}
	// Interrupt any in-flight HTTP body read when the remote SSH command exits.
	input := sshRequestBody{ReadCloser: r.Body, response: response}
	stop := context.AfterFunc(ctx, func() {
		_ = response.SetReadDeadline(time.Now())
		_ = response.SetWriteDeadline(time.Now())
	})
	defer stop()
	w.Header().Set("Content-Type", "application/octet-stream")
	err = execstream.Exchange(ctx, api.controller.opener, execstream.PodCommand{
		Pod: worker, Container: "firecracker",
		Args: []string{"/usr/local/bin/paseo-firecracker", "connect-ssh"},
	}, input, flushedResponse{w, response})
	if err != nil {
		api.controller.logError(err)
	}
}

type sshRequestBody struct {
	io.ReadCloser
	response *http.ResponseController
}

func (b sshRequestBody) Close() error {
	_ = b.response.SetReadDeadline(time.Now())
	return b.ReadCloser.Close()
}

type flushedResponse struct {
	io.Writer
	response *http.ResponseController
}

func (w flushedResponse) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err == nil {
		err = w.response.Flush()
	}
	return n, err
}
