//go:build linux

package parkingauthority

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/parking"
)

const budget = 3 * time.Second

type request struct {
	Principal string `json:"principal"`
	Sandbox   string `json:"sandbox"`
	ID        string `json:"operationId,omitempty"`
	Revision  string `json:"expectedRevision,omitempty"`
}

func (p pool) serve(ctx context.Context, w http.ResponseWriter, r *http.Request) int {
	if r.Method != "POST" || r.ProtoMajor != 1 || r.ProtoMinor != 1 || r.RequestURI != r.URL.Path ||
		r.ContentLength < 1 || r.ContentLength > parking.MaxBody || len(r.TransferEncoding) != 0 ||
		len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" {
		return 400
	}
	for _, name := range []string{"Content-Encoding", "X-Paseo-Sandbox-Api", "X-Paseo-Backend-Principal", "Authorization", "Expect", "Upgrade", "Trailer"} {
		if len(r.Header.Values(name)) != 0 {
			return 400
		}
	}
	var q request
	raw, e := io.ReadAll(io.LimitReader(r.Body, parking.MaxBody+1))
	if e != nil || len(raw) != int(r.ContentLength) || !strict(raw, &q) || q.ID != "" && !id.MatchString(q.ID) {
		return 400
	}
	target, ok := p.targets[pair{q.Principal, q.Sandbox}]
	if !ok {
		return 404
	}
	switch r.URL.Path {
	case "/v1/parking/status":
		if q.Revision != "" {
			return 400
		}
		s, e := target.Lookup(ctx, q.ID)
		if e != nil || ctx.Err() != nil {
			return 409
		}
		body := encoded(s)
		if len(body) > parking.MaxBody {
			return 409
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(body)
		return 0
	case "/v1/parking/park", "/v1/parking/requeue":
		if !p.accept {
			return 403
		}
		if q.ID == "" || !digest(q.Revision) {
			return 400
		}
		op := parking.Operation{Action: strings.TrimPrefix(r.URL.Path, "/v1/parking/"), ID: q.ID, ExpectedRevision: q.Revision}
		if target.Apply(ctx, op) != nil || ctx.Err() != nil {
			return 409
		}
		return 204
	default:
		return 404
	}
}
func (p pool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Connection", "close")
	w.Header().Set("Cache-Control", "no-store")
	if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		w.WriteHeader(403)
		return
	}
	if code := p.serve(r.Context(), w, r); code != 0 {
		w.WriteHeader(code)
	}
}

func credentials(c Config) (*tls.Config, error) {
	// Resolve exactly one mounted trust revision. A rollout starts a new
	// process and revalidates the original assignment and history.
	dir, e := filepath.EvalSymlinks(filepath.Join(c.TLSDir, "..data"))
	if e != nil || filepath.Dir(dir) != c.TLSDir {
		return nil, errHeld
	}
	read := func(name string) ([]byte, error) {
		path := filepath.Join(dir, name)
		if v, e := filepath.EvalSymlinks(path); e != nil || v != path {
			return nil, errHeld
		}
		return bounded(path, 1<<16)
	}
	ca, e := read("ca.crt")
	if e != nil {
		return nil, errHeld
	}
	block, rest := pem.Decode(ca)
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		return nil, errHeld
	}
	root, e := x509.ParseCertificate(block.Bytes)
	if e != nil || !root.IsCA || root.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, errHeld
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	crt, e := read("tls.crt")
	if e != nil {
		return nil, errHeld
	}
	key, e := read("tls.key")
	if e != nil {
		return nil, errHeld
	}
	cert, e := tls.X509KeyPair(crt, key)
	if e != nil || len(cert.Certificate) == 0 || hash(cert.Certificate[0]) == c.ControllerLeaf {
		return nil, errHeld
	}
	server, e := x509.ParseCertificate(cert.Certificate[0])
	if e != nil || server.IsCA || len(server.DNSNames) != 1 || len(server.ExtKeyUsage) != 1 || server.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth ||
		time.Now().Before(server.NotBefore) || !time.Now().Before(server.NotAfter) {
		return nil, errHeld
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}, SessionTicketsDisabled: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			if s.ServerName != server.DNSNames[0] || len(s.VerifiedChains) == 0 || len(s.PeerCertificates) == 0 || s.DidResume {
				return errHeld
			}
			leaf := s.PeerCertificates[0]
			if leaf.IsCA || hash(leaf.Raw) != c.ControllerLeaf || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth ||
				len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != c.ControllerDNS || leaf.VerifyHostname(c.ControllerDNS) != nil {
				return errHeld
			}
			return nil
		},
	}, nil
}

// NewServer validates every configured target before opening a listener.
func NewServer(c Config) (*http.Server, error) {
	return newServer(newLifetime(context.Background()), c, Services{}, nil)
}
func NewServerWithServices(c Config, s Services) (*Server, error) {
	life := newLifetime(context.Background())
	srv, e := newServer(life, c, s, nil)
	if e != nil {
		life.stop()
		return nil, errHeld
	}
	return &Server{srv, life}, nil
}
func newServer(life *lifetime, c Config, s Services, build func(context.Context) (Services, error)) (*http.Server, error) {
	ctx := life.ctx
	p, e := enroll(c)
	if e != nil {
		return nil, errHeld
	}
	tc, e := credentials(c)
	if e != nil {
		return nil, errHeld
	}
	if ctx.Err() != nil {
		return nil, errHeld
	}
	if p.accept && build != nil {
		s, e = build(ctx)
		if e != nil || ctx.Err() != nil {
			return nil, errHeld
		}
	}
	if d, ok := s.Effects.(interface {
		BoundCustody() Custody
		Close() error
	}); ok && !missing(d) {
		life.drain = func() { _ = d.Close() }
	}
	if e := p.startWith(life, s); e != nil {
		return nil, errHeld
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{Addr: c.Listen, TLSConfig: tc, Handler: p, Protocols: protocols, ReadTimeout: budget, WriteTimeout: budget, MaxHeaderBytes: 4096,
		ErrorLog: log.New(io.Discard, "", 0)}
	type deadline struct{}
	srv.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return context.WithValue(ctx, deadline{}, time.Now().Add(budget))
	}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		until, ok := r.Context().Value(deadline{}).(time.Time)
		if !ok {
			w.WriteHeader(403)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), until)
		defer cancel()
		p.ServeHTTP(w, r.WithContext(ctx))
	})
	srv.SetKeepAlivesEnabled(false)
	return srv, nil
}

// Run has no implicit activation. Only the dedicated entry point supplies
// a validated absolute config filename and the cancellation context.
func Run(ctx context.Context, configPath string) error {
	return RunWithServices(ctx, configPath, Services{})
}
func RunWithServices(ctx context.Context, configPath string, s Services) error {
	return run(ctx, configPath, s, nil)
}

// RunWithFactory opens the enrolled configuration exactly once. Only an
// explicitly accepting authority may load linked suppliers. All suppliers
// must use the provided lifetime for work retained after an HTTP response.
func RunWithFactory(ctx context.Context, configPath string, build func(context.Context) (Services, error)) error {
	return run(ctx, configPath, Services{}, build)
}
func run(parent context.Context, configPath string, s Services, build func(context.Context) (Services, error)) error {
	if parent == nil {
		return errHeld
	}
	life := newLifetime(parent)
	defer life.stop()
	ctx := life.ctx
	if !absolute(configPath) || ctx.Err() != nil || os.Geteuid() == 0 {
		return errHeld
	}
	b, e := bounded(configPath, 1<<20)
	var c Config
	if e != nil || !strict(b, &c) {
		return errHeld
	}
	srv, e := newServer(life, c, s, build)
	if e != nil {
		return errHeld
	}
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	l, e := new(net.ListenConfig).Listen(ctx, "tcp", srv.Addr)
	if e != nil {
		return errHeld
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	e = srv.ServeTLS(l, "", "")
	if errors.Is(e, http.ErrServerClosed) && ctx.Err() != nil {
		return nil
	}
	return errHeld
}
