package controller

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/parking"
)

// Use the real Gateway transport and controller with a local mTLS endpoint.
func TestManualGatewayCycle(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed=%v", delayed), func(t *testing.T) {
			f := newManual(t, parkingPool)
			directory, roots := parkingIdentity(t)
			server := httptest.NewUnstartedServer(f.h)
			server.EnableHTTP2 = true
			server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
			server.StartTLS()
			defer server.Close()
			ca := filepath.Join(directory, "ca.crt")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			token := strings.Repeat("Z", 48)
			hash := sha256.Sum256([]byte(token))
			no := false
			policy, err := gateway.NewPolicy(gateway.Config{
				Backends:   map[string]gateway.BackendConfig{"basic": {URL: "https://standard.example.test"}, "workspace": {URL: server.URL, CAFile: &ca}},
				Pools:      map[string]gateway.PoolConfig{"standard": {Backend: "basic", Pool: "standard", Privileged: &no}, "tools": {Backend: "workspace", Pool: "tools", Privileged: &no}},
				Principals: map[string]gateway.PrincipalConfig{"client": {TokenSHA256: hex.EncodeToString(hash[:]), Pools: []string{"tools"}, BackendPrincipals: map[string]string{"workspace": "worker"}}}})
			if err != nil {
				t.Fatal(err)
			}
			g := gateway.NewGateway(policy, gateway.RouteStore{Directory: t.TempDir()}, gateway.Upstream{CredentialsDirectory: directory}, &stubLeader{accept: true})
			var availability bool
			request := func(method, path string, data any) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "/v1/gateway/"+path, strings.NewReader(string(wireJSON(data))))
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set(apiHeader, "2")
				if availability {
					r.Header.Set(parking.AvailabilityHeader, "1")
				}
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Paseo-Parking-Target", strings.TrimPrefix(gateway.WorkspacePath(gateway.WorkspaceKey("client", "spoofed"), "tools"), "/v1/sandboxes/"))
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				if w.Code/100 != 2 {
					t.Fatalf("%s %d %s", path, w.Code, w.Body.String())
				}
				return w
			}
			launch := map[string]any{"profile": "tools", "root": "/workspace/demo", "git": map[string]string{"layout": "none"}}
			request("PUT", "sandboxes/demo", launch)
			f.name = f.api.pod.Metadata.Name
			call := func(action, id, rev string) parking.Result {
				q := parking.Request{WorkspaceID: "demo", OperationID: id, ExpectedRevision: rev}
				w := request("POST", "parking/"+action, q)
				result, ok := parking.ParseResult(w.Body, action, q)
				if !ok {
					t.Fatalf("invalid %s reply", action)
				}
				return result
			}
			s := call("status", "", "")
			if !s.CanPark || call("park", "pause", s.Revision).State != "parking" {
				t.Fatalf("no parking %#v", s)
			}
			f.retire(t, f.api.pod)
			s = call("status", "", "")
			if !s.CanRequeue {
				t.Fatalf("missing parked state %#v", s)
			}
			f.api.pending = delayed
			ack := call("requeue", "restore", s.Revision)
			if ack.State != "restoring" || ack.CanRequeue || ack.CanPark || ack.OperationID != "restore" {
				t.Fatalf("bad ack %#v", ack)
			}
			for _, id := range []string{"", "restore"} {
				got := call("status", id, "")
				if delayed && got.State != "restoring" || !delayed && got.State != "running" {
					t.Fatalf("wrong readiness %#v", got)
				}
			}
			if delayed {
				f.api.pod.Status.Phase = "Running"
				f.api.pod.Status.Conditions[0].Status = "True"
				if s = call("status", "", ""); s.State != "running" || !s.CanPark {
					t.Fatalf("not ready %#v", s)
				}
			}
			// A running receipt can outlive a restored Pod. Simulate idle
			// retirement, then exercise both hops with old and new readers.
			pod := f.api.pod
			if err := f.api.DeleteWorkspace(t.Context(), pod, true); err != nil {
				t.Fatal(err)
			}
			stoppedContainers(t, pod)
			if err := f.c.writers.retireCandidate(t.Context(), pod); err != nil || f.api.pod != nil {
				t.Fatal("retirement failed")
			}
			_, seq, err := f.c.parkingRecord(f.name)
			if err != nil || seq == 0 {
				t.Fatal("missing journal")
			}
			q := parking.Request{WorkspaceID: "demo"}
			assigned := parking.GatewayRequest{Request: q, ExpectedProfile: "tools", ExpectedPrivileged: &no}
			for _, availability = range []bool{false, true, false} {
				w := request("POST", "parking/status", assigned)
				var got parking.Result
				want := q.Held("authority_unavailable")
				if availability {
					want = q.Held("no_active_instance")
				}
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != want {
					t.Fatalf("negotiation %t: %#v", availability, got)
				}
				if _, ok := parking.ParseResult(w.Body, "status", q); ok == availability {
					t.Fatal("legacy reader contract")
				}
				if call("status", "pause", "").State != "parked" || call("status", "restore", "").State != "unknown" {
					t.Fatal("historical state changed")
				}
			}
			if _, after, err := f.c.parkingRecord(f.name); err != nil || after != seq || f.api.creates != 2 || f.api.deletes != 2 {
				t.Fatal("observation changed workspace")
			}
			// A second assignment also gets proof, ignoring the spoofed target.
			f.api.pending = false
			w := request("PUT", "sandboxes/ordinary", launch)
			var reply struct{ Start struct{ Cold string } }
			if err = json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Start.Cold == "" {
				t.Fatalf("ordinary warm selection skipped %s", w.Body)
			}
			q = parking.Request{WorkspaceID: "ordinary"}
			ordinary := request("POST", "parking/status", parking.GatewayRequest{Request: q, ExpectedProfile: "tools", ExpectedPrivileged: &no})
			if got, ok := parking.ParseResult(ordinary.Body, "status", q); !ok || !got.CanPark {
				t.Fatal("missing proof for ordinary assignment")
			}
		})
	}
}
