package controller

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/execstream"
	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

type workloadAPI struct {
	c   *Controller
	cfg *workloadConfig
}

func (a *workloadAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg, c := a.cfg, a.c
	id, stream := cfg.route(r)
	if id == "" {
		reject(w, 404, "Unknown workload endpoint.")
		return
	}
	if stream && r.Method != "POST" || !stream && r.Method != "GET" && r.Method != "PUT" && r.Method != "DELETE" {
		reject(w, 405, "Unsupported workload operation.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(r.Header.Values("Authorization")) != 1 || tok == "" || len(tok) > 8192 {
		reject(w, 401, "Pod token required.")
		return
	}
	identity, err := c.jobs.ReviewPodToken(ctx, tok, cfg.Audience, cfg.ServiceAccount)
	if err != nil {
		report(w, err)
		return
	}
	if identity.Name == "" || identity.UID == "" {
		reject(w, 401, "Invalid Pod token.")
		return
	}
	var size int64
	if r.Method == "PUT" {
		value := r.Header.Get(cfg.SizeHeader)
		size, err = strconv.ParseInt(value, 10, 64)
		if err != nil || len(r.Header.Values(cfg.SizeHeader)) != 1 || size <= 0 || size > cfg.MaxSize || strconv.FormatInt(size, 10) != value || r.ContentLength > cfg.MaxBodyBytes {
			reject(w, 400, "Invalid input size.")
			return
		}
	}
	p, err := c.client.GetWorkspace(ctx, identity.Name)
	if err != nil {
		report(w, err)
		return
	}
	if p == nil || p.Metadata.UID != identity.UID || slotWorkspace(p) == "" {
		reject(w, 403, "Workspace unavailable.")
		return
	}
	key := slotWorkspace(p)
	unlock, err := c.acquire(ctx, key)
	if err != nil {
		report(w, err)
		return
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	p, err = c.client.GetWorkspace(ctx, identity.Name)
	if err != nil {
		report(w, err)
		return
	}
	if p == nil || p.Metadata.Name != identity.Name || p.Metadata.UID != identity.UID || slotWorkspace(p) != key || p.Metadata.DeletionTimestamp != nil || !c.writers.owns(p, p.Metadata.Labels[principalLabel]) {
		reject(w, 403, "Workspace unavailable.")
		return
	}
	pool := p.Metadata.Annotations[poolAnnotation]
	t, ok := cfg.Pools[pool]
	_, permitted := c.pool(p.Metadata.Labels[principalLabel], pool)
	if !ok || !permitted {
		reject(w, 403, "Workload unavailable.")
		return
	}
	if !c.compatibleRunning(p.Metadata.Labels[principalLabel], key, p) {
		reject(w, 409, incompatibleAssignment().Message)
		return
	}
	release, ok := c.leader.EnterMutation(ctx)
	if !ok {
		retry(w, "Controller unavailable.")
		return
	}
	defer release()
	pin := jobPin{Pod: identity.Name, ParentUID: identity.UID, Name: t.jobName(identity.UID, id), Label: t.OwnerLabel}
	job, err := c.jobs.GetTemporaryJob(ctx, pin.Name)
	if err != nil {
		report(w, err)
		return
	}
	if job != nil {
		pin.UID = job.Metadata.UID
	}
	if job != nil && (!pin.owns(job) || !c.recorded(key, pin)) {
		reject(w, 404, "Workload unavailable.")
		return
	}
	if ctx.Err() != nil || !c.leader.Accepting() {
		retry(w, "Controller unavailable.")
		return
	}
	result := map[string]string{"job": pin.Name}
	switch r.Method {
	case "DELETE":
		if job != nil {
			if err = c.jobs.DeleteTemporaryJob(ctx, job); err != nil {
				report(w, err)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case "PUT":
		if job != nil {
			reject(w, 409, "Workload already exists.")
			return
		}
		pin, err = a.create(ctx, p, t, id, pin)
		if errors.Is(err, leadership.ErrConflict) {
			reject(w, 409, "Workload already exists.")
			return
		}
		if err != nil {
			report(w, err)
			return
		}
	default:
		if job == nil || job.Finished() || job.Metadata.DeletionTimestamp != nil {
			reject(w, 404, "Workload unavailable.")
			return
		}
		if !stream {
			sendJSON(w, 200, result)
			return
		}
	}
	ctx, finish := c.streams.start(ctx, pin.ParentUID)

	unlock()
	unlock = nil

	lookup := ctx
	if stream {
		var stop context.CancelFunc
		lookup, stop = context.WithTimeout(ctx, 3*time.Second)
		defer stop()
	}
	worker, err := a.wait(lookup, pin)
	if err == nil {
		err = a.exchange(ctx, w, r, worker, t, id, size, stream)
	}
	interrupted := ctx.Err() != nil
	finish()
	if stream {
		if worker == "" {
			reject(w, 503, "Worker unavailable.")
		}
		return
	}
	if err != nil || interrupted || !c.leader.Accepting() {
		// Join the transfer before reacquiring the lock. A concurrent Park
		// holds the lock through cancellation and owns its own cleanup.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if release, err := c.acquire(cleanup, key); err == nil {
			defer release()
			current, e := c.jobs.GetTemporaryJob(cleanup, pin.Name)
			if e == nil && pin.owns(current) && c.recorded(key, pin) && cleanup.Err() == nil && c.leader.Accepting() && current.Metadata.DeletionTimestamp == nil {
				if e = c.jobs.DeleteTemporaryJob(cleanup, current); e != nil && c.logError != nil {
					c.logError(e)
				}
			}
		}
		reject(w, 503, "Workload input failed.")
		return
	}
	sendJSON(w, http.StatusCreated, result)
}

func (a *workloadAPI) wait(ctx context.Context, pin jobPin) (string, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		pods, err := a.c.client.ListWorkspacePods(ctx, "batch.kubernetes.io/controller-uid="+pin.UID)
		if err != nil {
			return "", err
		}
		if len(pods) > 1 {
			return "", errParkingUnavailable
		}
		if len(pods) == 1 {
			p := &pods[0]
			if !pin.ownsWorker(p) || p.Metadata.DeletionTimestamp != nil || p.Status.Phase == "Failed" || p.Status.Phase == "Succeeded" {
				return "", errParkingUnavailable
			}
			if p.Status.Phase == "Running" {
				job, err := a.c.jobs.GetTemporaryJob(ctx, pin.Name)
				if err != nil || !pin.owns(job) || job.Finished() || job.Metadata.DeletionTimestamp != nil || ctx.Err() != nil || !a.c.leader.Accepting() {
					return "", errParkingUnavailable
				}
				return p.Metadata.Name, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *workloadAPI) exchange(ctx context.Context, w http.ResponseWriter, r *http.Request, worker string, t jobTemplate, id string, size int64, stream bool) error {
	response := http.NewResponseController(w)
	if stream && r.ProtoMajor == 1 {
		if err := response.EnableFullDuplex(); err != nil {
			reject(w, 503, "Duplex unavailable.")
			return err
		}
	}
	args := arguments(t.InputCommand, id, size)
	body := r.Body
	var output io.Writer = io.Discard
	if stream {
		args = t.StreamCommand
	} else {
		body = http.MaxBytesReader(w, body, a.cfg.MaxBodyBytes)
	}
	socket, err := a.c.opener(ctx, execstream.PodCommand{Pod: worker, Container: t.Container["name"].(string), Args: args, Stdin: true})
	if err != nil {
		if stream {
			reject(w, 503, "Worker unavailable.")
		}
		return err
	}
	defer socket.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = response.SetReadDeadline(time.Now())
		_ = response.SetWriteDeadline(time.Now())
	})
	defer stop()
	if stream {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if err = response.Flush(); err != nil {
			return err
		}
		output = workloadOutput{w, response}
	}
	return execstream.Exchange(ctx, socket, &workloadInput{stop: stop, ReadCloser: body, response: response}, output, stream)
}

type workloadInput struct {
	complete atomic.Bool
	stop     func() bool
	io.ReadCloser
	response *http.ResponseController
}

func (in *workloadInput) Read(buf []byte) (int, error) {
	n, err := in.ReadCloser.Read(buf)
	if err == io.EOF {
		in.complete.Store(true)
	}
	return n, err
}

func (in *workloadInput) Close() error {
	// A forced read deadline can cancel the request. Preserve the final
	// HTTP chunk when the worker has already finished writing its reply.
	in.stop()
	// After EOF the HTTP server may already be reading the next request.
	// Expiring that read cancels this successful transfer as well.
	if !in.complete.Load() {
		_ = in.response.SetReadDeadline(time.Now())
	}
	return in.ReadCloser.Close()
}

type workloadOutput struct {
	io.Writer
	response *http.ResponseController
}

func (out workloadOutput) Write(b []byte) (int, error) {
	n, err := out.Writer.Write(b)
	if err == nil {
		err = out.response.Flush()
	}
	return n, err
}
