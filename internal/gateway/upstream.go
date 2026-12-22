package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
	"github.com/lerenn/paseo-kubepools/internal/parking"
	"github.com/lerenn/paseo-kubepools/internal/tlsfiles"
)

const (
	workspaceAPIHeader          = "X-Paseo-Sandbox-Api"
	workspaceAPISupportedHeader = "X-Paseo-Sandbox-Api-Supported"
	backendPrincipalHeader      = "X-Paseo-Backend-Principal"
	initialWorkspaceAPI         = "2"
)

// Upstream owns the outbound mTLS configuration. Each call loads current
// credentials before dialing, so secret rotations apply to the next stream.
type Upstream struct {
	CredentialsDirectory string
}

func (u Upstream) RoundTrip(ctx context.Context, route Route, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return nil, fmt.Errorf("invalid controller request path")
	}
	cert, err := tlsfiles.LoadProjectedKeyPair(u.CredentialsDirectory)
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(route.CAFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("invalid controller trust root")
	}
	transport := newUpstreamTransport(&tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		RootCAs:      roots,
	})
	req, err := http.NewRequestWithContext(ctx, method, route.Origin+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(backendPrincipalHeader, route.Principal)
	if route.parkingAvailability && method == http.MethodPost && path == "/v1/parking/status" {
		req.Header.Set(parking.AvailabilityHeader, "1")
	}
	if route.parkingTarget != "" && method == http.MethodPut && path == "/v1/sandboxes/"+route.parkingTarget {
		req.Header.Set("X-Paseo-Parking-Target", route.parkingTarget)
	}
	lifecycle.Forward(ctx, req.Header)
	req.Header.Set(workspaceAPIHeader, initialWorkspaceAPI)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if strings.HasPrefix(path, "/v1/parking/") {
		// A submitted operation must never acquire a replayable request body.
		req.GetBody = nil
	}
	if contentType == "application/octet-stream" || strings.HasPrefix(path, "/v1/parking/") {
		req.Header.Set("X-Paseo-Sandbox-Profile", route.Pool)
		if route.Privileged {
			req.Header.Set("X-Paseo-Sandbox-Privileged", "true")
		} else {
			req.Header.Set("X-Paseo-Sandbox-Privileged", "false")
		}
	}
	return doUpstream(transport, req, 30*time.Second)
}

func newUpstreamTransport(config *tls.Config) *http.Transport {
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	return &http.Transport{
		Protocols:           protocols,
		TLSClientConfig:     config,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableCompression:  true,
	}
}

func doUpstream(transport *http.Transport, req *http.Request, headerTimeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timedOut := make(chan struct{})
	timer := time.AfterFunc(headerTimeout, func() {
		cancel(fmt.Errorf("controller response timed out"))
		close(timedOut)
	})
	resp, err := transport.RoundTrip(req.WithContext(ctx))
	if !timer.Stop() {
		<-timedOut
	}
	if err != nil {
		cause := context.Cause(ctx)
		cancel(nil)
		transport.CloseIdleConnections()
		if cause != nil {
			return nil, cause
		}
		return nil, err
	}
	if cause := context.Cause(ctx); resp.ProtoMajor != 2 || cause != nil {
		resp.Body.Close()
		cancel(nil)
		transport.CloseIdleConnections()
		if cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("controller requires HTTP/2")
	}
	resp.Body = &upstreamBody{ReadCloser: resp.Body, idleCleanup: func() {
		cancel(nil)
		transport.CloseIdleConnections()
	}}
	return resp, nil
}

type upstreamBody struct {
	io.ReadCloser
	idleCleanup func()
}

func (b *upstreamBody) Close() error {
	err := b.ReadCloser.Close()
	b.idleCleanup()
	return err
}

func controllerSupportsAPI(response *http.Response) bool {
	echoed := response.Header.Values(workspaceAPIHeader)
	if response.StatusCode != http.StatusConflict && len(echoed) > 0 &&
		(len(echoed) != 1 || echoed[0] != initialWorkspaceAPI) {
		return false
	}
	supported := response.Header.Values(workspaceAPISupportedHeader)
	if len(supported) == 0 {
		return true // Legacy peer, which uses level 2.
	}
	for _, part := range strings.Split(strings.Join(supported, ","), ",") {
		if strings.TrimSpace(part) == initialWorkspaceAPI {
			return true
		}
	}
	return false
}
