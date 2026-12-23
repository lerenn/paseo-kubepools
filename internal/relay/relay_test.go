package relay

import (
	"bufio"
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestUpstreamURLScope(t *testing.T) {
	for _, raw := range []string{
		"http://private/mcp/agents", "https://private/mcp/agents?extra=yes", "https://user@private/mcp/agents",
		"https://private/mcp/agents/", "https://private/other", "https://private:65536/mcp/agents",
	} {
		if _, err := ParseUpstream(raw); err == nil {
			t.Errorf("accepted invalid relay target: %s", raw)
		}
	}
}

func TestRelayForwardsScopedSSEAndProbeOverVerifiedTLS(t *testing.T) {
	type sent struct {
		path   string
		header http.Header
		body   string
		host   string
	}
	received := make(chan sent, 8)
	finish := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		received <- sent{r.RequestURI, r.Header, string(data), r.Host}
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Mcp-Session-Id", "fixture-session")
		w.Header().Set("Connection", "Retry-After")
		w.Header().Set("Retry-After", "3600")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
			_, _ = io.WriteString(w, "data: second\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw})
	target, err := ParseUpstream(upstream.URL + Route)
	if err != nil {
		t.Fatal(err)
	}
	local := httptest.NewServer(New(target, func() ([]byte, error) { return ca, nil }))
	defer local.Close()
	client := local.Client()
	client.Timeout = 5 * time.Second
	call := func(path, method, host string, authenticated bool) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, local.URL+path, strings.NewReader(`{"jsonrpc":"2.0"}`))
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2025-03-26")
		req.Header.Set("Origin", "https://example.test")
		req.Header.Set("Connection", "Origin")
		req.Header.Set("X-Forwarded-Host", "invalid")
		if authenticated {
			req.Header.Set("Authorization", "Bearer fixture")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, req := range []struct {
		path, method, host string
		expected           int
	}{
		{"/", "GET", "", 404}, {"/mcp/agents/extra", "POST", "", 404}, {"/mcp/agents%2f", "GET", "", 404},
		{Route, "PATCH", "", 405}, {Route, "GET", "untrusted.test", 421},
	} {
		resp := call(req.path, req.method, req.host, false)
		resp.Body.Close()
		if resp.StatusCode != req.expected {
			t.Fatalf("%+v => %d", req, resp.StatusCode)
		}
	}
	if len(received) != 0 {
		t.Fatal("failed requests reached the upstream")
	}
	if err := Probe(context.Background(), strings.TrimPrefix(local.URL, "http://")); err != nil {
		t.Fatalf("readiness probe failed: %v", err)
	}
	if len(received) != 0 {
		t.Fatal("local readiness contacted the upstream")
	}
	path := Route + "?callerAgentId=fixture%2Bagent"
	response := call(path, "POST", "", true)
	defer response.Body.Close()
	if response.StatusCode != 200 || response.Header.Get("Mcp-Session-Id") != "fixture-session" ||
		response.Header.Get("Retry-After") != "" {
		t.Fatalf("unexpected response %d, %v", response.StatusCode, response.Header)
	}
	read := bufio.NewReader(response.Body)
	if first, err := read.ReadString('\n'); err != nil || first != "data: first\n" {
		t.Fatalf("stream did not flush first event: %q, %v", first, err)
	}
	close(finish)
	if final, err := io.ReadAll(read); err != nil || string(final) != "\ndata: second\n\n" {
		t.Fatalf("stream did not deliver second event: %q, %v", final, err)
	}
	request := <-received
	if request.path != path || request.host != target.Host || request.body != `{"jsonrpc":"2.0"}` ||
		request.header.Get("Mcp-Protocol-Version") != "2025-03-26" || request.header.Get("Origin") != "" ||
		request.header.Get("User-Agent") != "" || request.header.Get("X-Forwarded-Host") != "" {
		t.Fatalf("unexpected headers or payload: %+v", request)
	}

	untrusted := httptest.NewServer(New(target, func() ([]byte, error) { return []byte("invalid trust"), nil }))
	defer untrusted.Close()
	resp, err := untrusted.Client().Get(untrusted.URL + Route)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || len(received) != 0 {
		t.Fatal("invalid CA was allowed through to the upstream")
	}
	wrongHost, err := ParseUpstream(strings.Replace(upstream.URL, "127.0.0.1", "localhost", 1) + Route)
	if err != nil {
		t.Fatal(err)
	}
	mismatched := httptest.NewServer(New(wrongHost, func() ([]byte, error) { return ca, nil }))
	defer mismatched.Close()
	resp, err = mismatched.Client().Get(mismatched.URL + Route)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || len(received) != 0 {
		t.Fatal("wrong TLS identity was allowed through to the upstream")
	}
}

func TestRelayCancelsUpstreamAfterDownstreamDisconnect(t *testing.T) {
	disconnected := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(disconnected)
	}))
	defer upstream.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw})
	target, err := ParseUpstream(upstream.URL + Route)
	if err != nil {
		t.Fatal(err)
	}
	local := httptest.NewServer(New(target, func() ([]byte, error) { return ca, nil }))
	defer local.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, local.URL+Route, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := local.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("unexpected relay status: %d", resp.StatusCode)
	}
	cancel()
	select {
	case <-disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream connection survived canceled relay request")
	}
}
