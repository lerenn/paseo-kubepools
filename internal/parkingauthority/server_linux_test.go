//go:build linux

package parkingauthority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

func secureFixture(t *testing.T) (*fixture, *tls.Config) {
	f := makeFixture(t)
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	must(t, e)
	root := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	der, e := x509.CreateCertificate(rand.Reader, root, root, pub, priv)
	must(t, e)
	root, e = x509.ParseCertificate(der)
	must(t, e)
	pool := x509.NewCertPool()
	pool.AddCert(root)
	leaf := func(n int64, dns string, usage x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		pub, key, e := ed25519.GenerateKey(rand.Reader)
		must(t, e)
		cert := &x509.Certificate{SerialNumber: big.NewInt(n), NotBefore: root.NotBefore, NotAfter: root.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, DNSNames: []string{dns}}
		raw, e := x509.CreateCertificate(rand.Reader, cert, root, pub, priv)
		must(t, e)
		pk, e := x509.MarshalPKCS8PrivateKey(key)
		must(t, e)
		crt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})
		k := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})
		pair, e := tls.X509KeyPair(crt, k)
		must(t, e)
		return pair, crt, k
	}
	client, _, _ := leaf(2, f.cfg.ControllerDNS, x509.ExtKeyUsageClientAuth)
	f.cfg.ControllerLeaf = hash(client.Certificate[0])
	f.reload()
	f.c.ControllerLeaf = f.cfg.ControllerLeaf
	f.publish()
	name := "authority.example.invalid"
	_, crt, k := leaf(3, name, x509.ExtKeyUsageServerAuth)
	dir := filepath.Join(f.cfg.TLSDir, "revision")
	must(t, os.Mkdir(dir, 0700))
	must(t, os.Symlink("revision", filepath.Join(f.cfg.TLSDir, "..data")))
	for n, b := range map[string][]byte{"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), "tls.crt": crt, "tls.key": k} {
		must(t, os.WriteFile(filepath.Join(dir, n), b, 0600))
	}
	return f, &tls.Config{ServerName: name, RootCAs: pool, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{client}}
}
func TestServer(t *testing.T) {
	f, tc := secureFixture(t)
	owner := &fakeOwner{f: f}
	s, e := NewServerWithServices(f.cfg, owner.services())
	must(t, e)
	l, e := net.Listen("tcp", "127.0.0.1:0")
	must(t, e)
	done := make(chan error, 1)
	go func() { done <- s.ServeTLS(l, "", "") }()
	defer func() { s.Close(); <-done }()
	requestTLS := func(config *tls.Config, path, raw, header string) (int, []byte) {
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		r, e := http.NewRequestWithContext(ctx, "POST", "https://"+l.Addr().String()+"/v1/parking/"+path, strings.NewReader(raw))
		must(t, e)
		r.Header.Set("Content-Type", "application/json")
		if header != "" {
			r.Header.Set(header, "2")
		}
		tr := &http.Transport{TLSClientConfig: config, DisableKeepAlives: true, DisableCompression: true}
		resp, e := tr.RoundTrip(r)
		if e != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		out, e := io.ReadAll(resp.Body)
		must(t, e)
		require(t, resp.Close && resp.Proto == "HTTP/1.1")
		return resp.StatusCode, out
	}
	q := request{Principal: f.target.a.Principal, Sandbox: f.target.pair.sandbox}
	body := string(encoded(q))
	absent := tc.Clone()
	absent.Certificates = nil
	code, _ := requestTLS(absent, "status", body, "")
	require(t, code == 0)
	code, b := requestTLS(tc, "status", body, "")
	v, ok := parking.ParseSnapshot(bytes.NewReader(b))
	require(t, code == 200 && ok && v.CanPark)
	for _, raw := range []string{body + "{}", strings.Replace(body, "principal", "Principal", 1), strings.Replace(body, "principal", `principal":"x","prin\u0063ipal`, 1), strings.TrimSuffix(body, "}") + `,"subject":"x"}`, strings.TrimSuffix(body, "}") + `,"operationId":null}`, strings.Repeat("x", 4097)} {
		code, _ = requestTLS(tc, "status", raw, "")
		require(t, code == 400)
	}
	code, _ = requestTLS(tc, "status", body, "X-Paseo-Sandbox-Api")
	require(t, code == 400)
	op := f.c.Approval.Grant.operation()
	q.ID = op.ID
	q.Revision = op.ExpectedRevision
	code, b = requestTLS(tc, "park", string(encoded(q)), "")
	require(t, code == 204 && len(b) == 0)
	code, _ = requestTLS(tc, "park", string(encoded(q)), "")
	require(t, code == 409)
	q.Revision = ""
	code, b = requestTLS(tc, "status", string(encoded(q)), "")
	v, ok = parking.ParseSnapshot(bytes.NewReader(b))
	require(t, code == 200 && ok && v.Matches(q.Principal, q.Sandbox, op.ID) && *v.Operation == op)
}
func TestConfig(t *testing.T) {
	f, _ := secureFixture(t)
	raw := encoded(f.cfg)
	var c Config
	require(t, strict(raw, &c))
	for _, b := range [][]byte{append([]byte(`{"mode":"accept",`), raw[1:]...), bytes.Replace(raw, []byte("listen"), []byte("Listen"), 1), []byte("{}")} {
		var v Config
		require(t, !strict(b, &v))
	}
	c.ControllerLeaf = sum("different")
	_, e := NewServer(c)
	require(t, e != nil)
	require(t, Run(t.Context(), "relative") != nil)
	c = f.cfg
	c.Mode = "read-only"
	p, e := enroll(c)
	must(t, e)
	for _, target := range p.targets {
		v, e := target.Lookup(t.Context(), "")
		must(t, e)
		require(t, !v.CanPark)
	}
}
func TestProjection(t *testing.T) {
	f := makeFixture(t)
	op := f.c.Approval.Grant.operation()
	f.c.Proposal = f.c.Approval.Grant.Original
	f.c.Approval = approval{}
	f.refresh("projection")
	nonce := f.c.Proposal.Challenge
	p, e := f.target.ReadManualDecision(t.Context(), nonce, op)
	must(t, e)
	require(t, p == f.c.Proposal)
	require(t, f.target.Apply(t.Context(), op) != nil)
	_, e = f.target.ReadManualDecision(t.Context(), strings.ToUpper(nonce)+"x", op)
	require(t, e != nil)
	f.c.Proposal.BindingSHA256 = sum("replacement")
	f.publish()
	_, e = f.target.ReadManualDecision(t.Context(), nonce, op)
	require(t, e != nil)
}
