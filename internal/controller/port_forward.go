package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

func (c *Controller) PortForward(w http.ResponseWriter, r *http.Request, call Request, releaseAdmission func()) error {
	if port, err := strconv.ParseUint(call.PodPort, 10, 16); err != nil || port == 0 {
		return &Refusal{Status: http.StatusBadRequest, Message: "Invalid pod port."}
	}
	ctx := r.Context()
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	name := c.workspaceName(call)
	unlock, err := c.acquire(setup, name)
	if err != nil {
		return err
	}
	unlock = sync.OnceFunc(unlock)
	defer unlock()
	name, pod, err := c.find(setup, call.Principal, name)
	if err != nil {
		return err
	}
	if status := podStatus(pod); status == nil || !status.Ready || status.Deleting {
		return &Refusal{Status: http.StatusConflict, Message: "Workspace is not ready."}
	}
	poolName := pod.Metadata.Annotations[poolAnnotation]
	pool, ok := c.pool(call.Principal, poolName)
	if !ok || r.Header.Get("X-Paseo-Sandbox-Profile") != poolName ||
		r.Header.Get("X-Paseo-Sandbox-Privileged") != fmt.Sprint(pool.docker) {
		return &Refusal{Status: http.StatusForbidden, Message: "Pool access is unavailable."}
	}

	conn, err := c.client.OpenPortForward(setup, pod.Metadata.Name)
	if err != nil {
		return err
	}
	defer conn.Close()
	stopCanceled := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCanceled()
	stopSetup := context.AfterFunc(setup, func() { _ = conn.Close() })
	defer stopSetup()

	headers := make(http.Header)
	headers.Set("port", call.PodPort)
	headers.Set("requestID", "0")
	headers.Set("streamType", "error")
	errorStream, err := conn.CreateStream(headers)
	if err != nil {
		return err
	}
	_ = errorStream.Close() // The Kubernetes error stream only sends data to us.
	dataHeaders := headers.Clone()
	dataHeaders.Set("streamType", "data")
	data, err := conn.CreateStream(dataHeaders)
	if err != nil {
		return err
	}
	if !stopSetup() {
		return setup.Err()
	}
	cancel()
	// Publish the same workspace drain as exec before releasing admission.
	// A successor cannot park a writer with a forward on the previous leader.
	end := c.leader.ExecStarted(name)
	defer end()
	c.touch(name, 1)
	defer c.touch(name, -1)
	unlock()
	releaseAdmission()

	go func() {
		if n, _ := io.Copy(io.Discard, errorStream); n > 0 {
			_ = conn.Close()
		}
	}()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	response := http.NewResponseController(w)
	if err := response.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
	go func() {
		if _, err := io.Copy(data, r.Body); err != nil {
			_ = conn.Close()
			return
		}
		_ = data.Close()
	}()
	if _, err := io.Copy(portForwardWriter{w, response}, data); err != nil && ctx.Err() == nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

type portForwardWriter struct {
	writer   io.Writer
	response *http.ResponseController
}

func (w portForwardWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	if err == nil {
		err = w.response.Flush()
	}
	return n, err
}
