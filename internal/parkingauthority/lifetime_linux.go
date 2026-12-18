//go:build linux

package parkingauthority

import (
	"context"
	"net"
	"net/http"
	"sync"
)

// The lifetime is owned by the serving process. A caller cannot extend
// it by substituting another context for a retained capability.
type lifetime struct {
	drain   func()
	once    sync.Once
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	pending sync.WaitGroup
}

func newLifetime(parent context.Context) *lifetime {
	ctx, cancel := context.WithCancel(parent)
	return &lifetime{ctx: ctx, cancel: cancel}
}
func (l *lifetime) stop() {
	l.mu.Lock()
	l.cancel()
	l.mu.Unlock()
	l.pending.Wait()
	l.once.Do(func() {
		if l.drain != nil {
			l.drain()
		}
	})
}
func (t Target) alive() bool {
	if t.life == nil {
		return t.services == nil
	}
	return t.life.ctx.Err() == nil
}
func (t Target) enter(ctx context.Context) (context.Context, func(), error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, nil, errHeld
	}
	l := t.life
	if l == nil {
		if t.services != nil {
			return nil, nil, errHeld
		}
		return ctx, func() {}, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil {
		return nil, nil, errHeld
	}
	l.pending.Add(1)
	child, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.ctx, cancel)
	return child, func() { stop(); cancel(); l.pending.Done() }, nil
}

// Server cancels retained capabilities on either shutdown path and on
// return from ServeTLS. The raw server is deliberately private.
type Server struct {
	http *http.Server
	life *lifetime
}

func (s *Server) ServeTLS(l net.Listener, cert, key string) error {
	defer s.life.stop()
	return s.http.ServeTLS(l, cert, key)
}
func (s *Server) Close() error {
	s.life.cancel()
	defer s.life.stop()
	return s.http.Close()
}
func (s *Server) Shutdown(ctx context.Context) error {
	s.life.cancel()
	defer s.life.stop()
	return s.http.Shutdown(ctx)
}
