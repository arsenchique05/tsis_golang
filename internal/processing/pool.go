// Package processing contains the worker pool that evaluates players
// asynchronously (Checkpoint 2) and its context handling (Checkpoint 3).
//
// Architecture:
//
//	Submit(id) ──► bounded channel (queue) ──► worker 1 ┐
//	                                           worker 2 ├──► PlayerService (locks) ──► repository
//	                                           worker N ┘
//
// Ownership: the Pool OWNS the queue channel. Only the pool closes it, and
// only after it has stopped accepting submissions. Workers only receive.
//
// Contexts: every evaluation runs under a context derived from the pool's OWN
// base context (never from an HTTP request or from the OS-signal context), with
// a per-task timeout. So a client that disconnects cannot cancel a task that was
// already accepted, and Ctrl+C alone does not abort running tasks: they are
// cancelled only when the shutdown deadline expires (see ShutdownContext).
package processing

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"footballers/internal/domain"
	"footballers/internal/service"
)

var (
	// ErrQueueFull is returned by Submit when the queue has no free slot.
	// Submit never blocks: a full queue means "reject".
	ErrQueueFull = errors.New("task queue is full")
	// ErrPoolNotStarted is returned by Submit before Start was called.
	ErrPoolNotStarted = errors.New("worker pool is not started")
	// ErrPoolStopped is returned by Submit and Start after shutdown began.
	ErrPoolStopped = errors.New("worker pool is stopped")
	// ErrAlreadyStarted is returned when Start is called twice.
	ErrAlreadyStarted = errors.New("worker pool is already started")
	// ErrInvalidConfig is returned by NewPool for unusable settings.
	ErrInvalidConfig = errors.New("invalid pool configuration")
	// ErrShutdownTimeout is returned by ShutdownContext when its context expired
	// before every worker had finished. Completion of accepted tasks is then not
	// guaranteed: running evaluations are cancelled and the rest are marked Failed.
	ErrShutdownTimeout = errors.New("shutdown deadline expired before all workers finished")
)

// MinWorkers is the smallest allowed pool size (the specification requires at least 2).
const MinWorkers = 2

// DefaultTaskTimeout is used when Config.TaskTimeout is zero.
const DefaultTaskTimeout = 30 * time.Second

// Evaluator turns a player snapshot into a report. It must not touch shared
// state, and it MUST honour ctx: return promptly (with ctx.Err() or an error
// wrapping it) once ctx is done. An evaluator that ignores ctx cannot be
// stopped, because Go cannot kill a goroutine from outside.
type Evaluator func(ctx context.Context, p domain.Player) (domain.Report, error)

// Config describes a pool.
type Config struct {
	Workers     int           // number of worker goroutines, >= MinWorkers
	QueueSize   int           // capacity of the bounded queue, >= 1
	Evaluate    Evaluator     // nil means the default (domain.Evaluate)
	TaskTimeout time.Duration // per-evaluation timeout; 0 means DefaultTaskTimeout; must not be negative
}

type state int

const (
	stateNew state = iota
	stateRunning
	stateStopped
)

// Pool is a fixed set of worker goroutines fed by a bounded queue of player IDs.
type Pool struct {
	svc         *service.PlayerService
	eval        Evaluator
	workers     int
	taskTimeout time.Duration

	// baseCtx is the parent of every task context. cancel aborts them all; it is
	// called when the shutdown deadline expires, and (to release resources) when
	// the pool has finished.
	baseCtx context.Context
	cancel  context.CancelFunc

	// queue carries player IDs (not players): the single source of truth for a
	// player's data stays in the repository, workers always re-read it.
	queue chan int

	// mu guards state AND the act of sending to / closing queue. Submit holds
	// the read lock while it checks the state and sends; stopAccepting takes the
	// write lock to flip the state and close the channel. So a send can never
	// happen on a closed channel.
	mu    sync.RWMutex
	state state

	stopping chan struct{} // closed once, when the pool stops accepting submissions
	done     chan struct{} // closed once, when every worker goroutine has exited

	wg   sync.WaitGroup // counts live worker goroutines
	live atomic.Int32   // same number, readable at any time (see ActiveWorkers)
}

// NewPool validates the configuration and builds a pool. Workers are not
// running until Start is called.
func NewPool(svc *service.PlayerService, cfg Config) (*Pool, error) {
	if svc == nil {
		return nil, fmt.Errorf("%w: service is nil", ErrInvalidConfig)
	}
	if cfg.Workers < MinWorkers {
		return nil, fmt.Errorf("%w: need at least %d workers, got %d", ErrInvalidConfig, MinWorkers, cfg.Workers)
	}
	if cfg.QueueSize < 1 {
		return nil, fmt.Errorf("%w: queue size must be >= 1, got %d", ErrInvalidConfig, cfg.QueueSize)
	}
	if cfg.TaskTimeout < 0 {
		return nil, fmt.Errorf("%w: task timeout must not be negative, got %v", ErrInvalidConfig, cfg.TaskTimeout)
	}
	eval := cfg.Evaluate
	if eval == nil {
		eval = defaultEvaluator
	}
	timeout := cfg.TaskTimeout
	if timeout == 0 {
		timeout = DefaultTaskTimeout
	}

	// The base context is deliberately rooted in Background, not in any request
	// or signal context (see the package comment).
	baseCtx, cancel := context.WithCancel(context.Background())
	return &Pool{
		svc:         svc,
		eval:        eval,
		workers:     cfg.Workers,
		taskTimeout: timeout,
		baseCtx:     baseCtx,
		cancel:      cancel,
		queue:       make(chan int, cfg.QueueSize),
		stopping:    make(chan struct{}),
		done:        make(chan struct{}),
	}, nil
}

// defaultEvaluator is domain.Evaluate plus an up-front context check. The
// domain function itself stays pure and knows nothing about contexts.
func defaultEvaluator(ctx context.Context, p domain.Player) (domain.Report, error) {
	if err := ctx.Err(); err != nil {
		return domain.Report{}, err
	}
	return domain.Evaluate(p)
}

// Start launches the worker goroutines. It can be called only once.
func (p *Pool) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch p.state {
	case stateRunning:
		return ErrAlreadyStarted
	case stateStopped:
		return ErrPoolStopped
	}
	p.state = stateRunning

	// Add BEFORE starting the goroutines: if Add happened inside them, Wait could
	// run first and return while workers were still about to start.
	p.wg.Add(p.workers)
	p.live.Add(int32(p.workers))
	for i := 0; i < p.workers; i++ {
		go p.worker()
	}
	go p.watch()
	return nil
}

// watch waits (once, in one goroutine) for all workers and then publishes the
// fact by closing done. Shutdown callers select on done, so none of them needs
// its own goroutine to wait on the WaitGroup, and none can be left behind.
func (p *Pool) watch() {
	p.wg.Wait()
	p.cancel() // nothing is running any more: release the context's resources
	close(p.done)
}

// Submit is SubmitContext with a background context.
func (p *Pool) Submit(id int) error {
	return p.SubmitContext(context.Background(), id)
}

// SubmitContext puts a player in the queue and returns immediately; it does not
// wait for the evaluation. Behaviour when the queue is full: it does NOT block,
// it returns ErrQueueFull and leaves the player Pending.
//
// ctx covers only the SUBMISSION. If it is already done, nothing is queued and
// the player stays Pending. Once the player is accepted, ctx no longer matters:
// the evaluation runs under the pool's own context, so cancelling an HTTP
// request cannot cancel a task that was accepted.
//
// Errors: ctx.Err(), ErrPoolNotStarted, ErrPoolStopped, ErrQueueFull, plus
// domain.ErrPlayerNotFound / domain.ErrInvalidTransition from the service
// (unknown player, or player already queued/processing/done).
func (p *Pool) SubmitContext(ctx context.Context, id int) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("submit player %d: %w", id, err)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	switch p.state {
	case stateNew:
		return ErrPoolNotStarted
	case stateStopped:
		return ErrPoolStopped
	}

	// Pending -> Queued BEFORE the send: once the ID is in the channel a worker
	// may take it immediately, and it expects to find the player Queued.
	if _, err := p.svc.MarkQueued(id); err != nil {
		return fmt.Errorf("submit player %d: %w", id, err)
	}

	select {
	case p.queue <- id:
		return nil
	default:
		// Queue full. No worker has seen this ID, so rolling back is safe.
		if _, err := p.svc.UnmarkQueued(id); err != nil {
			return fmt.Errorf("submit player %d: %w", id, errors.Join(ErrQueueFull, err))
		}
		return fmt.Errorf("submit player %d: %w", id, ErrQueueFull)
	}
}

// stopAccepting flips the pool to "stopped" and closes the queue, exactly once.
// From this moment every Submit returns ErrPoolStopped. close() does not discard
// buffered items, so the workers still receive everything already accepted.
func (p *Pool) stopAccepting() {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch p.state {
	case stateStopped:
		return // a previous call already did it
	case stateNew:
		// Never started: there are no workers to wait for.
		p.state = stateStopped
		close(p.queue)
		close(p.stopping)
		p.cancel()
		close(p.done)
	default:
		p.state = stateStopped
		close(p.queue)
		close(p.stopping)
	}
}

// ShutdownContext stops accepting new submissions, lets the workers finish every
// task that was already accepted, and waits until all workers have exited, but
// no longer than ctx allows.
//
// If ctx is done first, the pool is aborted: running evaluations are cancelled
// through their contexts, tasks still waiting in the queue are marked Failed
// without being evaluated, and ErrShutdownTimeout (wrapping ctx.Err()) is
// returned immediately. The workers then finish on their own; Done reports when.
//
// It is safe to call concurrently with Submit and safe to call more than once.
func (p *Pool) ShutdownContext(ctx context.Context) error {
	p.stopAccepting()

	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
	}

	// Both channels may have been ready at once; do not report a timeout for a
	// pool that did finish in time.
	select {
	case <-p.done:
		return nil
	default:
	}
	p.cancel()
	return fmt.Errorf("%w: %w", ErrShutdownTimeout, ctx.Err())
}

// Shutdown is ShutdownContext without a deadline: it waits as long as it takes.
func (p *Pool) Shutdown() {
	_ = p.ShutdownContext(context.Background()) // cannot fail without a deadline
}

// Stopping returns a channel that is closed as soon as the pool stops accepting
// new submissions.
func (p *Pool) Stopping() <-chan struct{} { return p.stopping }

// Done returns a channel that is closed when every worker goroutine has exited.
func (p *Pool) Done() <-chan struct{} { return p.done }

// ActiveWorkers returns how many worker goroutines are currently alive.
func (p *Pool) ActiveWorkers() int { return int(p.live.Load()) }

// worker takes IDs until the queue is closed AND empty, then exits.
func (p *Pool) worker() {
	defer p.wg.Done() // registered first, so it runs last
	defer p.live.Add(-1)

	for id := range p.queue {
		p.process(id)
	}
}

// process runs one evaluation. All shared-state changes go through the service
// (short critical sections); the evaluation itself runs with NO lock held.
// Whatever happens, the player ends in Completed or Failed, never stuck in
// Processing.
func (p *Pool) process(id int) {
	// Claim the player. If this fails the player is not Queued any more (for
	// example it was deleted); there is nothing for this worker to do.
	player, err := p.svc.StartProcessing(id)
	if err != nil {
		return
	}

	// The pool was aborted while this ID was waiting in the queue: do not start
	// the evaluation, just record why.
	if err := p.baseCtx.Err(); err != nil {
		p.fail(id, err)
		return
	}

	report, err := p.runEvaluation(player)
	if err != nil {
		// Never mark a failed, timed-out or cancelled evaluation as Completed.
		p.fail(id, err)
		return
	}
	// If this update fails the player was deleted meanwhile and there is nobody
	// left to inform.
	_, _ = p.svc.CompleteProcessing(id, report)
}

// fail records the failure. An error here means the player was deleted meanwhile.
func (p *Pool) fail(id int, err error) {
	_, _ = p.svc.FailProcessing(id, failureReason(err))
}

// failureReason makes timeouts and cancellations recognisable in the stored reason.
func failureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout: " + err.Error()
	case errors.Is(err, context.Canceled):
		return "canceled: " + err.Error()
	default:
		return err.Error()
	}
}

// runEvaluation gives the evaluation its own deadline. The context is derived
// from the pool's base context, so it ends when the timeout expires OR the pool
// is aborted, whichever comes first. defer cancel() releases the timer.
func (p *Pool) runEvaluation(player domain.Player) (domain.Report, error) {
	ctx, cancel := context.WithTimeout(p.baseCtx, p.taskTimeout)
	defer cancel()
	return p.evaluate(ctx, player)
}

// evaluate calls the evaluator and turns a panic into an error, so one bad
// task cannot kill a worker (and, through it, the whole program).
func (p *Pool) evaluate(ctx context.Context, player domain.Player) (r domain.Report, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("evaluator panic: %v", rec)
		}
	}()
	return p.eval(ctx, player)
}
