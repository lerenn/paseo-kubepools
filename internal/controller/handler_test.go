package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type stubOperations struct {
	Operations
	called Request
}

func (s *stubOperations) Launch(_ context.Context, call Request) (any, error) {
	s.called = call
	return map[string]any{"sandbox": nil}, nil
}

type stubLeader struct {
	accept bool
	active int
}

func (s *stubLeader) Accepting() bool { return s.accept }
func (s *stubLeader) EnterMutation(context.Context) (func(), bool) {
	if !s.accept {
		return nil, false
	}
	s.active++
	return func() { s.active-- }, true
}

func TestControllerLaunchAdmission(t *testing.T) {
	operation := &stubOperations{}
	leader := &stubLeader{accept: true}
	handler, err := New(map[string]Principal{"paseo": {GatewayIdentity: "gateway.example.test", Pools: []string{"standard"}}}, false, leader, operation)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, api, dns, pool string
		ready                bool
		want                 int
	}{
		{name: "verified gateway", api: "2", dns: "gateway.example.test", pool: "standard", ready: true, want: 200},
		{name: "legacy unversioned", dns: "gateway.example.test", pool: "standard", ready: true, want: 200},
		{name: "version refused", api: "1", dns: "gateway.example.test", pool: "standard", ready: true, want: 409},
		{name: "wildcard refused", api: "2", dns: "*.example.test", pool: "standard", ready: true, want: 401},
		{name: "pool refused", api: "2", dns: "gateway.example.test", pool: "other", ready: true, want: 403},
		{name: "nonholder refused", api: "2", dns: "gateway.example.test", pool: "standard", want: 503},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			leader.accept = tc.ready
			operation.called = Request{}
			req := httptest.NewRequest(http.MethodPut, "/v1/sandboxes/team%2Fworkspace", strings.NewReader(`{"profile":"`+tc.pool+`"}`))
			req.Header.Set("X-Paseo-Backend-Principal", "paseo")
			if tc.api != "" {
				req.Header.Set(apiHeader, tc.api)
			}
			req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{tc.dns}}}}}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != tc.want || response.Header().Get(supportedHeader) != "2" || leader.active != 0 {
				t.Fatalf("status %d, headers %v, active %d, body %s", response.Code, response.Header(), leader.active, response.Body)
			}
			if tc.want == 200 {
				if operation.called.Principal != "paseo" || operation.called.Workspace != "team/workspace" ||
					operation.called.Pool != "standard" || response.Header().Get(apiHeader) != "2" {
					t.Fatalf("incorrect launch request %+v", operation.called)
				}
			} else if operation.called.Principal != "" {
				t.Fatalf("refused request reached backend: %+v", operation.called)
			}
			if tc.want == 503 && response.Header().Get(retryHeader) != "1" {
				t.Fatal("rollout refusal omitted retry header")
			}
		})
	}
}
