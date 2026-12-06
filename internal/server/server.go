// Package server runs the HTTP server together with the worker pool and
// coordinates their graceful shutdown.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"footballers/internal/processing"
)

// ErrInvalidConfig is returned by New for unusable settings.
var ErrInvalidConfig = errors.New("invalid server configuration")

// Config describes the server.
type Config struct {
	Addr            string                           // listen address, for example ":8080"
	ShutdownTimeout time.Duration                    // how long a graceful shutdown may take in total; must be > 0
	Logf            func(format string, args ...any) // optional progress messages; nil means silent
}

// Server owns the HTTP server and knows the pool, so that it can stop both in
// the right order.
type Server struct {
	cfg  Config
	http *http.Server
	pool *processing.Pool
}

// New builds a server around handler. The pool must be the one the handler
// submits to; Server does not start it, the caller does.
func New(cfg Config, handler http.Handler, pool *processing.Pool) (*Server, error) {
	if handler == nil || pool == nil {
		return nil, fmt.Errorf("%w: handler and pool are required", ErrInvalidConfig)
	}
	if cfg.ShutdownTimeout <= 0 {
		return nil, fmt.Errorf("%w: shutdown timeout must be positive, got %v", ErrInvalidConfig, cfg.ShutdownTimeout)
	}
	return &Server{
		cfg:  cfg,
		pool: pool,
		http: &http.Server{
			Addr:    cfg.Addr,
			Handler: handler,
			// Timeouts protect the server from slow or stuck clients.
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
	}, nil
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Logf != nil {
		s.cfg.Logf(format, args...)
	}
}

// ListenAndServe listens on the configured address and serves until ctx is done
// (typically cancelled by SIGINT/SIGTERM), then shuts down gracefully.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return errors.Join(fmt.Errorf("listen: %w", err), s.shutdown())
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln until ctx is done, then shuts down gracefully (see
// shutdown). It returns nil after a clean shutdown, or an error if the server
// failed or the shutdown deadline expired.
//
// ctx only TRIGGERS the shutdown. It is not used for the shutdown itself: it is
// already done at that point, so the shutdown gets a fresh context with its own
// timeout.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.http.Serve(ln) }()

	select {
	case err := <-serveErr:
		// The HTTP server stopped on its own (for example the listener failed).
		// The pool must not be left running.
		return errors.Join(fmt.Errorf("http server: %w", err), s.shutdown())
	case <-ctx.Done():
		s.logf("shutdown requested")
	}

	err := s.shutdown()
	<-serveErr // Serve returns http.ErrServerClosed once Shutdown/Close was called
	return err
}

// shutdown stops the pool and then the HTTP server, all within ShutdownTimeout.
//
//  1. Pool.ShutdownContext: new submissions are rejected from this moment
//     (POST /players answers 503), tasks that were already accepted are finished,
//     the workers exit. While this runs the HTTP server still answers GET, so
//     clients can collect results. If the deadline expires first, running
//     evaluations are cancelled and queued ones are marked Failed.
//  2. http.Server.Shutdown: closes the listener and waits for requests that are
//     in flight. If that cannot finish in time the connections are closed.
func (s *Server) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
	defer cancel()

	var errs []error

	s.logf("no longer accepting new tasks; finishing accepted tasks (timeout %s)", s.cfg.ShutdownTimeout)
	if err := s.pool.ShutdownContext(ctx); err != nil {
		s.logf("worker pool did not finish in time: %v", err)
		errs = append(errs, err)
	} else {
		s.logf("all accepted tasks finished, workers stopped")
	}

	if err := s.http.Shutdown(ctx); err != nil {
		s.logf("http server did not stop gracefully: %v", err)
		errs = append(errs, fmt.Errorf("http shutdown: %w", err))
		_ = s.http.Close() // force it: do not wait any longer
	} else {
		s.logf("http server stopped")
	}
	return errors.Join(errs...)
}
