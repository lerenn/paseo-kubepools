// Package relay implements the workspace's loopback-only MCP agent relay.
package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	Route   = "/mcp/agents"
	Address = "127.0.0.1:6767"
	CAFile  = "/mcp-trust/ca.crt"
)

var (
	upstreamPattern = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(?::[0-9]{1,5})?/mcp/agents$`)
	requestHeaders  = []string{"Accept", "Authorization", "Content-Type", "Content-Length",
		"Mcp-Protocol-Version", "Mcp-Session-Id", "Last-Event-Id", "Origin"}
	responseHeaders = []string{"Content-Type", "Cache-Control", "Content-Encoding",
		"Mcp-Protocol-Version", "Mcp-Session-Id", "Www-Authenticate", "Retry-After", "Allow"}
)

func ParseUpstream(raw string) (*url.URL, error) {
	if !upstreamPattern.MatchString(raw) {
		return nil, fmt.Errorf("MCP relay requires an HTTPS URL ending in /mcp/agents")
	}
	upstream, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if port := upstream.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil, fmt.Errorf("invalid MCP relay upstream port")
		}
	}
	return upstream, nil
}

func TrustRoots(ca []byte) (*x509.CertPool, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("invalid MCP relay CA bundle")
	}
	return roots, nil
}

type Handler struct {
	upstream url.URL
	loadCA   func() ([]byte, error)
}

func New(upstream *url.URL, loadCA func() ([]byte, error)) *Handler {
	return &Handler{upstream: *upstream, loadCA: loadCA}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, incoming *http.Request) {
	// Use the socket's actual address. Host is client-controlled.
	local, ok := incoming.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || incoming.Host != local.String() {
		w.WriteHeader(http.StatusMisdirectedRequest)
		return
	}
	target := incoming.RequestURI
	if target == "/readyz" && incoming.Method == http.MethodGet {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if target != Route && !strings.HasPrefix(target, Route+"?") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if !slices.Contains([]string{http.MethodGet, http.MethodPost, http.MethodDelete}, incoming.Method) {
		w.Header().Set("Allow", "GET, POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	ca, err := h.loadCA()
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	roots, err := TrustRoots(ca)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	dest := h.upstream
	dest.RawQuery, dest.ForceQuery = incoming.URL.RawQuery, incoming.URL.ForceQuery
	outgoing, err := http.NewRequestWithContext(incoming.Context(), incoming.Method, dest.String(), incoming.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	outgoing.Header = headersFor(incoming.Header, requestHeaders)
	outgoing.Header["User-Agent"] = nil // Suppress the default Go user agent.
	// Go represents Content-Length separately from the received header map.
	outgoing.ContentLength = -1
	outgoing.Header.Del("Content-Length")
	if !connectionTokens(incoming.Header)["content-length"] {
		outgoing.ContentLength = incoming.ContentLength
	}
	if incoming.Body == http.NoBody {
		outgoing.Body, outgoing.ContentLength = http.NoBody, 0
	}

	transport := newTransport(roots, dest.Hostname())
	defer transport.CloseIdleConnections()
	response, err := transport.RoundTrip(outgoing)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	controller := http.NewResponseController(w)
	if err := controller.EnableFullDuplex(); err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	for key, values := range headersFor(response.Header, responseHeaders) {
		w.Header()[key] = values
	}
	w.WriteHeader(response.StatusCode)
	if err := controller.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
	if _, err := io.Copy(streamWriter{w, controller}, response.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func connectionTokens(headers http.Header) map[string]bool {
	hop := make(map[string]bool)
	for _, entry := range headers.Values("Connection") {
		for _, name := range strings.Split(entry, ",") {
			hop[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	return hop
}

func headersFor(headers http.Header, allowed []string) http.Header {
	hop := connectionTokens(headers)
	out := make(http.Header)
	for _, name := range allowed {
		if values := headers.Values(name); !hop[strings.ToLower(name)] && len(values) != 0 {
			out[name] = slices.Clone(values)
		}
	}
	return out
}

func newTransport(roots *x509.CertPool, name string) *http.Transport {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	config := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, ServerName: name}
	return &http.Transport{
		Protocols:          protocols,
		DisableCompression: true,
		DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// Limit connection establishment without limiting an established MCP stream.
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			dialer := tls.Dialer{Config: config}
			return dialer.DialContext(ctx, network, address)
		},
	}
}

type streamWriter struct {
	writer     io.Writer
	controller *http.ResponseController
}

func (w streamWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}

func Probe(parent context.Context, address string) error {
	ctx, cancel := context.WithTimeout(parent, 2500*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/readyz", nil)
	if err != nil {
		return err
	}
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	response, err := transport.RoundTrip(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, copyErr := io.Copy(io.Discard, response.Body)
	if response.StatusCode != http.StatusNoContent {
		return errors.Join(fmt.Errorf("MCP relay probe expected HTTP 204, got %d", response.StatusCode), copyErr)
	}
	return copyErr
}
