package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"footballers/internal/api"
	"footballers/internal/domain"
	"footballers/internal/processing"
	"footballers/internal/repository"
	"footballers/internal/server"
	"footballers/internal/service"
)

// hangGuard is only a safety net: a bug becomes a failed test instead of a hung
// test run. Tests never use it to synchronize; they wait on channels.
const hangGuard = 5 * time.Second

// gate is an evaluator that lets a test decide when evaluations finish.
type gate struct {
	started chan int
	release chan struct{}
	once    sync.Once
}

func newGate() *gate { return &gate{started: make(chan int, 100), release: make(chan struct{})} }

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func (g *gate) eval(ctx context.Context, p domain.Player) (domain.Report, error) {
	g.started <- p.ID
	select {
	case <-g.release:
	case <-ctx.Done():
		return domain.Report{}, ctx.Err()
	}
	return domain.Evaluate(p)
}

func (g *gate) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(hangGuard):
		t.Fatal("timed out waiting for an evaluation to start")
	}
}

type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRecorder) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// indexOf returns the position of the first line containing s, or -1.
func (l *logRecorder) indexOf(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, line := range l.lines {
		if strings.Contains(line, s) {
			return i
		}
	}
	return -1
}

// app is a complete running application on a real local listener.
type app struct {
	svc    *service.PlayerService
	pool   *processing.Pool
	g      *gate
	logs   *logRecorder
	url    string
	client *http.Client
	cancel context.CancelFunc // plays the role of SIGTERM
	result chan error         // the value returned by Server.Serve
	waited bool
}

func startApp(t *testing.T, shutdownTimeout time.Duration) *app {
	t.Helper()
	svc := service.NewPlayerService(repository.NewMemoryRepository())
	g := newGate()
	pool, err := processing.NewPool(svc, processing.Config{Workers: 2, QueueSize: 4, Evaluate: g.eval})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(); err != nil {
		t.Fatal(err)
	}
	logs := &logRecorder{}
	srv, err := server.New(server.Config{ShutdownTimeout: shutdownTimeout, Logf: logs.logf}, api.NewHandler(svc, pool), pool)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	a := &app{
		svc: svc, pool: pool, g: g, logs: logs,
		url:    "http://" + ln.Addr().String(),
		client: &http.Client{Timeout: hangGuard, Transport: &http.Transport{DisableKeepAlives: true}},
		cancel: cancel,
		result: make(chan error, 1),
	}
	go func() { a.result <- srv.Serve(ctx, ln) }()

	t.Cleanup(func() { // if the test did not shut the server down itself
		if !a.waited {
			a.g.open()
			a.cancel()
			a.wait(t)
		}
	})
	return a
}

// wait returns what Serve returned, failing the test if it never returns.
func (a *app) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-a.result:
		a.waited = true
		return err
	case <-time.After(hangGuard):
		t.Fatal("Serve did not return: the shutdown is stuck")
		return nil
	}
}

func (a *app) post(t *testing.T, name string) (int, int) {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"nation":"Land","position":"MID","club":"Home FC"}`, name)
	resp, err := a.client.Post(a.url+"/players", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	var c struct {
		ID int `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&c)
	return resp.StatusCode, c.ID
}

func (a *app) status(t *testing.T, id int) (int, string) {
	t.Helper()
	resp, err := a.client.Get(fmt.Sprintf("%s/players/%d", a.url, id))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	var p struct {
		Status string `json:"status"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&p)
	return resp.StatusCode, p.Status
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(hangGuard):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// 11 + 12. Graceful shutdown: new submissions are rejected as soon as it
// begins, accepted tasks are finished, workers exit, the server stops, and the
// steps happen in the documented order.
func TestGracefulShutdownFinishesAcceptedTasks(t *testing.T) {
	a := startApp(t, hangGuard)

	for i := 0; i < 3; i++ { // 2 running (the gate is closed) + 1 queued
		if code, _ := a.post(t, fmt.Sprintf("Accepted-%d", i)); code != http.StatusAccepted {
			t.Fatalf("POST %d: status = %d, want 202", i, code)
		}
	}
	a.g.waitStarted(t)
	a.g.waitStarted(t)

	a.cancel() // "SIGTERM"
	waitClosed(t, a.pool.Stopping(), "the pool to stop accepting")

	// Shutdown has begun but the accepted tasks are still unfinished.
	if code, _ := a.post(t, "TooLate"); code != http.StatusServiceUnavailable {
		t.Errorf("POST during shutdown: status = %d, want 503", code)
	}
	if _, err := a.svc.Get(4); !errors.Is(err, domain.ErrPlayerNotFound) {
		t.Errorf("a submission rejected during shutdown must not exist, Get err = %v", err)
	}
	// Reads still work while the tasks drain, so clients can collect results.
	if code, st := a.status(t, 1); code != http.StatusOK || st != "processing" {
		t.Errorf("GET during shutdown: status %d, state %q; want 200 and processing", code, st)
	}

	a.g.open() // let the accepted tasks finish
	if err := a.wait(t); err != nil {
		t.Fatalf("Serve returned %v, want nil after a clean shutdown", err)
	}

	waitClosed(t, a.pool.Done(), "the workers to exit")
	if got := a.pool.ActiveWorkers(); got != 0 {
		t.Errorf("ActiveWorkers = %d, want 0", got)
	}
	for id := 1; id <= 3; id++ {
		if p, err := a.svc.Get(id); err != nil || p.Processing != domain.Completed {
			t.Errorf("accepted player %d: %+v, %v; want Completed (a task was lost)", id, p, err)
		}
	}
	if _, err := a.client.Get(a.url + "/players/1"); err == nil {
		t.Error("the HTTP server still accepts connections after shutdown")
	}

	drained, stopped := a.logs.indexOf("all accepted tasks finished"), a.logs.indexOf("http server stopped")
	if drained < 0 || stopped < 0 || drained > stopped {
		t.Errorf("shutdown steps out of order or missing (pool drained at %d, http stopped at %d)", drained, stopped)
	}
}

// The shutdown deadline: if the tasks cannot finish in time, Serve still
// returns, reports the timeout, and leaves no task half-done.
func TestShutdownTimeoutIsReportedAndTasksAreAborted(t *testing.T) {
	a := startApp(t, 50*time.Millisecond) // the gate is never opened

	for i := 0; i < 3; i++ { // 2 running + 1 queued
		if code, _ := a.post(t, fmt.Sprintf("Stuck-%d", i)); code != http.StatusAccepted {
			t.Fatalf("POST %d: status = %d, want 202", i, code)
		}
	}
	a.g.waitStarted(t)
	a.g.waitStarted(t)

	a.cancel() // "SIGTERM"
	err := a.wait(t)
	if !errors.Is(err, processing.ErrShutdownTimeout) {
		t.Fatalf("Serve returned %v, want it to wrap ErrShutdownTimeout", err)
	}
	if a.logs.indexOf("did not finish in time") < 0 {
		t.Error("the timeout was not reported")
	}

	// The workers still terminate: running evaluations were cancelled, the queued
	// task was failed without being evaluated.
	waitClosed(t, a.pool.Done(), "the workers to exit after the abort")
	if got := a.pool.ActiveWorkers(); got != 0 {
		t.Errorf("ActiveWorkers = %d, want 0", got)
	}
	for id := 1; id <= 3; id++ {
		p, err := a.svc.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if p.Processing != domain.Failed || !strings.Contains(p.Failure, "canceled") {
			t.Errorf("player %d: Processing = %v, Failure = %q; want Failed because of the cancellation", id, p.Processing, p.Failure)
		}
		if p.Report != (domain.Report{}) {
			t.Errorf("player %d: an aborted task must not have a report, got %+v", id, p.Report)
		}
	}
}

// If the HTTP server stops by itself, the pool must not be left running.
func TestServeStopsPoolWhenServerFails(t *testing.T) {
	svc := service.NewPlayerService(repository.NewMemoryRepository())
	pool, err := processing.NewPool(svc, processing.Config{Workers: 2, QueueSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(server.Config{ShutdownTimeout: hangGuard}, api.NewHandler(svc, pool), pool)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close() // serving on a closed listener fails at once

	if err := srv.Serve(context.Background(), ln); err == nil {
		t.Fatal("Serve returned nil for a failed server")
	}
	waitClosed(t, pool.Stopping(), "the pool to stop accepting")
	waitClosed(t, pool.Done(), "the workers to exit")
}

func TestListenAndServeFailureStopsPool(t *testing.T) {
	svc := service.NewPlayerService(repository.NewMemoryRepository())
	pool, err := processing.NewPool(svc, processing.Config{Workers: 2, QueueSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(server.Config{Addr: "127.0.0.1:99999", ShutdownTimeout: hangGuard}, api.NewHandler(svc, pool), pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.ListenAndServe(context.Background()); err == nil {
		t.Fatal("ListenAndServe returned nil for an invalid address")
	}
	waitClosed(t, pool.Done(), "the workers to exit")
}

func TestNewValidatesConfig(t *testing.T) {
	svc := service.NewPlayerService(repository.NewMemoryRepository())
	pool, _ := processing.NewPool(svc, processing.Config{Workers: 2, QueueSize: 2})
	h := api.NewHandler(svc, pool)

	tests := []struct {
		name    string
		cfg     server.Config
		handler http.Handler
		pool    *processing.Pool
	}{
		{"zero shutdown timeout", server.Config{}, h, pool},
		{"negative shutdown timeout", server.Config{ShutdownTimeout: -time.Second}, h, pool},
		{"nil handler", server.Config{ShutdownTimeout: time.Second}, nil, pool},
		{"nil pool", server.Config{ShutdownTimeout: time.Second}, h, nil},
	}
	for _, tt := range tests {
		if _, err := server.New(tt.cfg, tt.handler, tt.pool); !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("%s: err = %v, want ErrInvalidConfig", tt.name, err)
		}
	}
}
