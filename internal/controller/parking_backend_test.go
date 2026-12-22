package controller

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/parking"
)

// Use a fresh, isolated client identity for every transport test.
func parkingIdentity(t *testing.T) (string, *x509.CertPool) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "material")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("material", filepath.Join(root, "..data")); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"client.example.test"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), cert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("client trust")
	}
	return root, roots
}

func TestParkingBackendMTLS(t *testing.T) {
	base, f, q := parkingHandler(t)
	dir, clients := parkingIdentity(t)
	var posts, reads atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.VerifiedChains) == 0 || r.TLS.Version != tls.VersionTLS13 || r.Proto != "HTTP/1.1" ||
			r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get(apiHeader) != "" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "" {
			t.Error("wrong protocol")
		}
		var input map[string]string
		if json.NewDecoder(r.Body).Decode(&input) != nil || input["principal"] != "worker" || input["sandbox"] != f.current.Sandbox {
			t.Error("wrong identity")
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/v1/parking/status":
			reads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if input["operationId"] == "" && len(input) == 2 {
				json.NewEncoder(w).Encode(f.current)
				return
			}
			if input["operationId"] == "first" && len(input) == 3 {
				json.NewEncoder(w).Encode(f.exact)
				return
			}
		case "/v1/parking/park":
			posts.Add(1)
			if input["expectedRevision"] != q.ExpectedRevision || len(input) != 4 {
				t.Error("unexpected operation")
			}
			switch input["operationId"] {
			case "redirect":
				http.Redirect(w, r, "/other", 307)
				return
			case "refuse":
				w.WriteHeader(503)
				return
			case "wrong-ack":
				w.WriteHeader(200)
				return
			default:
				w.WriteHeader(204)
				return
			}
		default:
			t.Error("unexpected destination")
		}
		w.WriteHeader(404)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients}
	server.StartTLS()
	defer server.Close()
	if err := os.WriteFile(filepath.Join(dir, "material", "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := configureParking(base, "", ""); got != base || err != nil {
		t.Fatal("default changed")
	}
	for _, bad := range []string{"", "http://example.test", "https://example.test/path", "https://example.test?x", "https://a@example.test", "https://example.test#x"} {
		if _, err := configureParking(base, bad, dir); err == nil {
			t.Fatal("bad origin accepted")
		}
	}
	if _, err := configureParking(base, server.URL, ""); err == nil {
		t.Fatal("missing trust")
	}
	noLeader := *base
	noLeader.leader = nil
	if _, err := configureParking(&noLeader, server.URL, dir); err == nil {
		t.Fatal("no leader")
	}
	direct := *base
	direct.allowDirect = true
	if _, err := configureParking(&direct, server.URL, dir); err == nil {
		t.Fatal("direct credentials")
	}
	h, err := configureParking(base, server.URL, dir)
	if err != nil {
		t.Fatal(err)
	}
	run := func(query parking.Request) parking.Result {
		return h.parkingResult(t.Context(), "worker", "small", "park", query, false)
	}
	if got := run(q); got.State != "parked" || posts.Load() != 1 || reads.Load() != 2 {
		t.Fatal(got)
	}
	for _, id := range []string{"redirect", "refuse", "wrong-ack", "missing"} {
		change := q
		change.OperationID = id
		before := posts.Load()
		if got := run(change); got != change.Unknown() || posts.Load() != before+1 {
			t.Fatal(got)
		}
	}
	// Losing the trust projection must invalidate even an established client.
	if err := os.WriteFile(filepath.Join(dir, "material", "ca.crt"), []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := run(q); got.State != "held" || posts.Load() != 5 {
		t.Fatal(got)
	}
}

func TestParkingRequiresMutualTLS(t *testing.T) {
	base, _, q := parkingHandler(t)
	dir, _ := parkingIdentity(t)
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	if err := os.WriteFile(filepath.Join(dir, "material", "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := configureParking(base, server.URL, dir)
	if err != nil {
		t.Fatal(err)
	}
	got := h.parkingResult(t.Context(), "worker", "small", "park", q, false)
	if got.State != "held" || calls.Load() != 0 {
		t.Fatal("request sent without mutual authentication")
	}
}
