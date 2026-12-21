package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/tlsfiles"
)

type Server struct {
	main                                *http.Server
	health                              *http.Server
	firecracker                         *http.Server
	handler                             *Handler
	certificateDirectory, gatewayCAFile string
	tlsConfig                           atomic.Pointer[tls.Config]
	draining                            atomic.Bool
}

func NewServer(address, healthAddress string, handler *Handler, certificateDirectory, gatewayCAFile string) (*Server, error) {
	if handler == nil {
		return nil, errors.New("controller handler is required")
	}
	server := &Server{handler: handler, certificateDirectory: certificateDirectory, gatewayCAFile: gatewayCAFile}
	if err := server.reload(); err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	server.main = &http.Server{
		Addr: address, Handler: http.HandlerFunc(server.serveMain), Protocols: protocols, ReadHeaderTimeout: 30 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				return server.tlsConfig.Load(), nil
			},
		},
	}
	if healthAddress != "" {
		server.health = &http.Server{Addr: healthAddress, Handler: http.HandlerFunc(server.serveHealth), ReadHeaderTimeout: 5 * time.Second}
	}
	return server, nil
}

func (s *Server) enableFirecracker(handler http.Handler) {
	s.firecracker = &http.Server{
		Addr: ":8444", ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.draining.Load() {
				retry(w, "Controller is not the active leader.")
				return
			}
			handler.ServeHTTP(w, r)
		}),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				config := s.tlsConfig.Load().Clone()
				config.ClientAuth = tls.NoClientCert
				config.ClientCAs = nil
				return config, nil
			},
		},
	}
}

func (s *Server) reload() error {
	certificate, err := tlsfiles.LoadProjectedKeyPair(s.certificateDirectory)
	if err != nil {
		return err
	}
	ca, err := os.ReadFile(s.gatewayCAFile)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid Gateway client CA")
	}
	clientAuth := tls.RequireAndVerifyClientCert
	if s.handler.allowDirect {
		clientAuth = tls.VerifyClientCertIfGiven
	}
	s.tlsConfig.Store(&tls.Config{
		MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"},
		Certificates: []tls.Certificate{certificate}, ClientCAs: roots, ClientAuth: clientAuth,
	})
	return nil
}

func (s *Server) serveMain(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() && r.URL.RequestURI() != "/healthz" {
		w.Header().Set(supportedHeader, "2")
		retry(w, "Controller is not the active leader.")
		return
	}
	s.handler.ServeHTTP(w, r)
}

func (s *Server) serveHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.RequestURI() != "/readyz" {
		reject(w, http.StatusNotFound, "Unknown endpoint.")
		return
	}
	ok := !s.draining.Load() && s.handler.ready()
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	sendJSON(w, status, map[string]bool{"ok": ok})
}

func (s *Server) Serve(ctx context.Context, logError func(error)) error {
	if logError == nil {
		logError = func(error) {}
	}
	listener, err := net.Listen("tcp", s.main.Addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	var healthErrors <-chan error
	if s.health != nil {
		probe, err := net.Listen("tcp", s.health.Addr)
		if err != nil {
			return err
		}
		defer probe.Close()
		results := make(chan error, 1)
		healthErrors = results
		go func() { results <- s.health.Serve(probe) }()
	}
	var firecrackerErrors <-chan error
	if s.firecracker != nil {
		vmListener, err := net.Listen("tcp", s.firecracker.Addr)
		if err != nil {
			return err
		}
		defer vmListener.Close()
		vmResults := make(chan error, 1)
		firecrackerErrors = vmResults
		go func() { vmResults <- s.firecracker.ServeTLS(vmListener, "", "") }()
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	results := make(chan error, 1)
	go func() { results <- s.main.ServeTLS(listener, "", "") }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-results:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case err := <-healthErrors:
			if !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("controller readiness listener: %w", err)
			}
			healthErrors = nil
		case err := <-firecrackerErrors:
			if !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("controller Firecracker listener: %w", err)
			}
			firecrackerErrors = nil
		case <-ticker.C:
			if err := s.reload(); err != nil {
				logError(err)
			}
		}
	}
}

func (s *Server) Drain(ctx context.Context) error {
	s.draining.Store(true)
	var healthErr error
	if s.health != nil {
		healthErr = s.health.Shutdown(ctx)
		if healthErr != nil {
			healthErr = errors.Join(healthErr, s.health.Close())
		}
	}
	if s.firecracker != nil {
		// Abort outstanding submissions so their request cancellation removes
		// any Job that has not finished receiving its disk.
		healthErr = errors.Join(healthErr, s.firecracker.Close())
	}
	if err := s.main.Shutdown(ctx); err != nil {
		return errors.Join(healthErr, err, s.main.Close())
	}
	return healthErr
}
