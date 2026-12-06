package processing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"footballers/internal/domain"
	"footballers/internal/service"
)

// startPoolCfg is startPool with a full Config (for TaskTimeout). The cleanup
// opens the gate and shuts the pool down even if the test failed early.
func startPoolCfg(t *testing.T, svc *service.PlayerService, cfg Config, g *gate) *Pool {
	t.Helper()
	if g != nil {
		cfg.Evaluate = g.eval
	}
	p, err := NewPool(svc, cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if err := p.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if g != nil {
			g.open()
		}
		p.Shutdown()
	})
	return p
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(hangGuard):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestNewPoolRejectsNegativeTaskTimeout(t *testing.T) {
	_, err := NewPool(newSvc(), Config{Workers: 2, QueueSize: 2, TaskTimeout: -time.Second})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("err = %v, want ErrInvalidConfig", err)
	}
}

// Timeout behaviour: an evaluation that outlives TaskTimeout is stopped through
// its context and the player is Failed, never Completed. Other tasks are not affected.
func TestTaskTimeoutMarksTaskFailed(t *testing.T) {
	svc := newSvc()
	slow, _ := svc.Register("Slow", "Land", domain.MID, "Home FC")
	fast, _ := svc.Register("Fast", "Land", domain.MID, "Home FC")

	eval := func(ctx context.Context, p domain.Player) (domain.Report, error) {
		if p.Name == "Slow" {
			<-ctx.Done() // can only end through the deadline: nobody else ends it
			return domain.Report{}, ctx.Err()
		}
		return domain.Evaluate(p)
	}
	pool, err := NewPool(svc, Config{Workers: 2, QueueSize: 4, Evaluate: eval, TaskTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(); err != nil {
		t.Fatal(err)
	}
	mustSubmit(t, pool, slow.ID)
	mustSubmit(t, pool, fast.ID)
	pool.Shutdown() // returns only after both evaluations are over

	s := mustGet(t, svc, slow.ID)
	if s.Processing != domain.Failed {
		t.Fatalf("slow: Processing = %v, want Failed", s.Processing)
	}
	if !strings.Contains(s.Failure, "timeout") {
		t.Errorf("slow: Failure = %q, want it to mention the timeout", s.Failure)
	}
	if s.Report != (domain.Report{}) {
		t.Errorf("a timed-out task must have no report, got %+v", s.Report)
	}
	f := mustGet(t, svc, fast.ID)
	if f.Processing != domain.Completed {
		t.Errorf("fast: Processing = %v, want Completed (a timeout must not affect other tasks)", f.Processing)
	}
	if got := pool.ActiveWorkers(); got != 0 {
		t.Errorf("ActiveWorkers = %d, want 0", got)
	}
}

// Cancellation of the submission: a context that is already done queues nothing
// and leaves the player in a valid state.
func TestSubmitContextCanceled(t *testing.T) {
	svc := newSvc()
	id := register(t, svc, 1)[0]
	p := startPool(t, svc, 2, 2, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := p.SubmitContext(ctx, id)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if st := mustGet(t, svc, id).Processing; st != domain.Pending {
		t.Fatalf("Processing = %v, want Pending", st)
	}

	// Nothing was left half-done: the same player can be submitted normally.
	if err := p.SubmitContext(context.Background(), id); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	p.Shutdown()
	if st := mustGet(t, svc, id).Processing; st != domain.Completed {
		t.Errorf("Processing = %v, want Completed", st)
	}
}

// The context given to SubmitContext (in the HTTP API: the request context)
// covers the submission only. Cancelling it later must not cancel a task that
// was already accepted.
func TestAcceptedTaskIgnoresSubmitContext(t *testing.T) {
	g := newGate()
	svc := newSvc()
	id := register(t, svc, 1)[0]
	p := startPool(t, svc, 2, 2, g)

	ctx, cancel := context.WithCancel(context.Background())
	if err := p.SubmitContext(ctx, id); err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t) // the evaluation is running
	cancel()         // the "request" is gone

	g.open()
	p.Shutdown()
	got := mustGet(t, svc, id)
	if got.Processing != domain.Completed {
		t.Errorf("Processing = %v (%q), want Completed: the submit context must not cancel the task",
			got.Processing, got.Failure)
	}
}

// Graceful shutdown with enough time: submissions are rejected as soon as it
// begins, but every accepted task is finished and the workers exit.
func TestShutdownContextWaitsForAcceptedTasks(t *testing.T) {
	g := newGate()
	svc := newSvc()
	ids := register(t, svc, 5)
	p := startPoolCfg(t, svc, Config{Workers: 2, QueueSize: 4}, g)

	for _, id := range ids[:4] { // 2 running + 2 queued
		mustSubmit(t, p, id)
	}
	g.waitStarted(t)
	g.waitStarted(t)

	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.ShutdownContext(ctx) }()

	waitClosed(t, p.Stopping(), "the pool to stop accepting")
	if err := p.Submit(ids[4]); !errors.Is(err, ErrPoolStopped) {
		t.Errorf("Submit during shutdown: err = %v, want ErrPoolStopped", err)
	}
	if st := mustGet(t, svc, ids[4]).Processing; st != domain.Pending {
		t.Errorf("rejected player Processing = %v, want Pending", st)
	}
	if isClosed(p.Done()) {
		t.Error("workers finished although the gate is still closed")
	}

	g.open()
	if err := <-result; err != nil {
		t.Fatalf("ShutdownContext: %v", err)
	}
	waitClosed(t, p.Done(), "workers to exit")
	if got := p.ActiveWorkers(); got != 0 {
		t.Errorf("ActiveWorkers = %d, want 0", got)
	}
	for _, id := range ids[:4] {
		if st := mustGet(t, svc, id).Processing; st != domain.Completed {
			t.Errorf("accepted player %d: Processing = %v, want Completed", id, st)
		}
	}
}

// Shutdown whose deadline expires: running evaluations are cancelled, queued
// tasks are failed without being evaluated, nothing is left Queued/Processing
// or marked Completed, the workers still terminate (no goroutine leak), and the
// error says what happened.
func TestShutdownContextDeadlineAbortsPool(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	tests := []struct {
		name    string
		ctx     context.Context
		wantErr error
	}{
		{"deadline exceeded", expired, context.DeadlineExceeded},
		{"canceled", canceled, context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGate() // never opened: only cancellation can end the evaluations
			svc := newSvc()
			ids := register(t, svc, 4)
			p := startPoolCfg(t, svc, Config{Workers: 2, QueueSize: 4}, g)

			for _, id := range ids { // 2 running + 2 queued
				mustSubmit(t, p, id)
			}
			g.waitStarted(t)
			g.waitStarted(t)

			err := p.ShutdownContext(tt.ctx)
			if !errors.Is(err, ErrShutdownTimeout) {
				t.Fatalf("err = %v, want ErrShutdownTimeout", err)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want it to wrap %v", err, tt.wantErr)
			}

			waitClosed(t, p.Done(), "workers to exit after the abort")
			if got := p.ActiveWorkers(); got != 0 {
				t.Errorf("ActiveWorkers = %d, want 0", got)
			}
			for _, id := range ids {
				got := mustGet(t, svc, id)
				if got.Processing != domain.Failed {
					t.Errorf("player %d: Processing = %v, want Failed", id, got.Processing)
				}
				if !strings.Contains(got.Failure, "canceled") {
					t.Errorf("player %d: Failure = %q, want it to mention the cancellation", id, got.Failure)
				}
				if got.Report != (domain.Report{}) {
					t.Errorf("player %d: aborted task must have no report, got %+v", id, got.Report)
				}
			}

			// A later call without a deadline just reports the finished shutdown.
			if err := p.ShutdownContext(context.Background()); err != nil {
				t.Errorf("second ShutdownContext: %v", err)
			}
		})
	}
}

// Shutdown works on a pool that was never started, and repeated calls are fine.
func TestShutdownContextIdempotentAndSafeBeforeStart(t *testing.T) {
	p, err := NewPool(newSvc(), Config{Workers: 2, QueueSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := p.ShutdownContext(context.Background()); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if !isClosed(p.Stopping()) || !isClosed(p.Done()) {
		t.Error("Stopping and Done must be closed after shutdown")
	}
	if err := p.Start(); !errors.Is(err, ErrPoolStopped) {
		t.Errorf("Start after shutdown: err = %v, want ErrPoolStopped", err)
	}

	started := startPool(t, newSvc(), 2, 2, nil)
	for i := 0; i < 3; i++ {
		if err := started.ShutdownContext(context.Background()); err != nil {
			t.Fatalf("started pool, call %d: %v", i, err)
		}
	}
}

// A shutdown that finishes in time must not be reported as a timeout even if
// the context is already done when the pool is idle.
func TestShutdownContextIdlePoolWithExpiredContextStillSucceeds(t *testing.T) {
	p := startPool(t, newSvc(), 2, 2, nil)
	p.Shutdown() // idle pool: all workers exit at once
	waitClosed(t, p.Done(), "workers to exit")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.ShutdownContext(ctx); err != nil {
		t.Errorf("err = %v, want nil: the pool had already finished", err)
	}
}
