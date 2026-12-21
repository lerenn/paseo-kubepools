package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/tlsfiles"
)

func ValidateUpstream(cfg Config, directory string) error {
	cert, err := tlsfiles.LoadProjectedKeyPair(directory)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return err
	}
	if cfg.ClientIdentity == "" || !slices.Contains(leaf.DNSNames, cfg.ClientIdentity) {
		return fmt.Errorf("Gateway client certificate does not match its configured identity")
	}
	for name, backend := range cfg.Backends {
		path := filepath.Join(directory, "ca.crt")
		if backend.CAFile != nil {
			path = *backend.CAFile
		}
		bundle, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !x509.NewCertPool().AppendCertsFromPEM(bundle) {
			return fmt.Errorf("invalid CA bundle for backend %q", name)
		}
	}
	return nil
}

type Server struct {
	http    *http.Server
	gateway *Gateway
	load    func() (tls.Certificate, error)
	cert    atomic.Pointer[tls.Certificate]
}

func NewServer(address string, gateway *Gateway, directory string) (*Server, error) {
	server := &Server{gateway: gateway, load: func() (tls.Certificate, error) {
		return tlsfiles.LoadProjectedKeyPair(directory)
	}}
	if err := server.reload(); err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	server.http = &http.Server{
		Addr:              address,
		Handler:           gateway,
		Protocols:         protocols,
		ReadHeaderTimeout: 30 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return server.cert.Load(), nil
			},
		},
	}
	return server, nil
}

func (s *Server) reload() error {
	cert, err := s.load()
	if err == nil {
		s.cert.Store(&cert)
	}
	return err
}

func (s *Server) Serve(ctx context.Context, logError func(error)) error {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				if err := s.reload(); err != nil {
					logError(err)
				}
			}
		}
	}()
	err := s.http.ListenAndServeTLS("", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Drain rejects new endpoint work immediately, lets HTTP/2 streams finish
// under the shared deadline, and forcibly closes connections once it expires.
func (s *Server) Drain(ctx context.Context) error {
	s.gateway.BeginDrain()
	if err := s.http.Shutdown(ctx); err != nil {
		return errors.Join(err, s.http.Close())
	}
	return nil
}
