# Footballers Registry

An in-memory registry of football players. Each player has a lifecycle (state machine):
contract changes, injuries, suspensions, loans, retirement.

- **Checkpoint 1 – Core Golang:** domain model, validation, transitions, repository, service, unit tests.
- **Checkpoint 2 – Concurrent processing:** players are *evaluated* (rating + market value)
  asynchronously by a **worker pool** fed by a **bounded queue**.
- **Checkpoint 3 – Application integration:** an **HTTP API** (`net/http`), **context** cancellation and
  timeouts, and **graceful shutdown**. Everything from Checkpoints 1 and 2 is preserved.

Standard library only. No external frameworks, no database.

## Build, run and test

Requires Go 1.21+.

```bash
go build -o footballers ./cmd/app     # build the HTTP server
./footballers                         # run it (or: go run ./cmd/app)

go run ./cmd/demo                     # console demo of Checkpoints 1-2 (no HTTP)

go test ./...                         # unit and integration tests
go test -race ./...                   # the same with the race detector
go vet ./...
gofmt -l .                            # must print nothing
```

Server flags (all optional):

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `:8080` | HTTP listen address |
| `-workers` | `3` | worker goroutines (at least 2) |
| `-queue` | `8` | capacity of the bounded task queue |
| `-task-timeout` | `5s` | timeout for evaluating one player |
| `-shutdown-timeout` | `10s` | maximum time a graceful shutdown may take |

Stop the server with **Ctrl+C** (SIGINT) or SIGTERM: it shuts down gracefully (see below).

## HTTP API

The "task" of this application is *evaluating a player*, so the resource is called a player.
`POST /players` creates a player and queues its evaluation; `GET /players/{id}` returns its state.
All bodies are JSON (`Content-Type: application/json`).

### `POST /players` – create a player and queue its evaluation

Request:

```json
{ "name": "Lionel Messi", "nation": "Argentina", "position": "FWD", "club": "Inter Miami" }
```

`position` is `GK`, `DEF`, `MID` or `FWD` (case-insensitive). `club` may be empty (a free agent).

Response `202 Accepted` (returned at once, without waiting for the evaluation):

```http
HTTP/1.1 202 Accepted
Location: /players/1
Content-Type: application/json

{"id":1,"status":"queued"}
```

`status` here is the state at acceptance. Use `GET` for the live state.

| Status | When |
|---|---|
| `202 Accepted` | player created and accepted by the worker pool |
| `400 Bad Request` | malformed or empty JSON, wrong field type, unknown field, more than one JSON object |
| `409 Conflict` | a player with the same name and nation already exists |
| `413 Request Entity Too Large` | body larger than 1 MiB |
| `422 Unprocessable Entity` | valid JSON, invalid data (empty name or nation, unknown position) |
| `405 Method Not Allowed` | other methods (header `Allow: POST`) |
| `503 Service Unavailable` | the **queue is full** (header `Retry-After: 1`), or the service is **shutting down** |
| `408 Request Timeout` | the request was cancelled before the player was accepted |

Errors always look like `{"error":"<message>"}`.

**All or nothing:** if the pool does not accept the player (503 or 408), the just-created player is
deleted again. A failed `POST` leaves nothing behind, so a client can simply retry it.

### `GET /players/{id}` – current state and result

```bash
curl -s localhost:8080/players/1
```

Completed:

```json
{
  "id": 1, "name": "Lionel Messi", "nation": "Argentina", "position": "FWD",
  "club": "Inter Miami", "contract": "Contracted", "availability": "Fit",
  "status": "completed",
  "result": { "rating": 80, "market_value_meur": 108, "summary": "FWD Lionel Messi: rating 80, value 108M EUR" }
}
```

`status` is one of `pending`, `queued`, `processing`, `completed`, `failed`. While the player is queued
or processing there is no `result`. A `failed` player has an `error` (the reason) and no `result`.

| Status | When |
|---|---|
| `200 OK` | player found |
| `400 Bad Request` | the id is not a positive integer |
| `404 Not Found` | no such player (or unknown path) |
| `405 Method Not Allowed` | other methods (header `Allow: GET`) |

### Try it

```bash
curl -i -X POST localhost:8080/players \
  -d '{"name":"Kylian Mbappe","nation":"France","position":"fwd","club":"Real Madrid"}'
curl -s localhost:8080/players/1
curl -i -X POST localhost:8080/players -d '{"name":'        # 400 malformed JSON
curl -i localhost:8080/players/99                           # 404
```

## Architecture

Dependencies point only downward; `domain` imports nothing.

```
cmd/app (flags, signals) ──► server ──► api (HTTP handlers) ──► processing (worker pool) ──► service ──► repository (interface)
                               │                  │                                            │              ◄── memory implementation
                               └──────────────────┴──────────────────────────────► domain ◄───┴──────────────────┘
```

```
footballers/
├── cmd/
│   ├── app/main.go                    # HTTP server: flags, signal handling, wiring
│   └── demo/main.go                   # console demo of Checkpoints 1-2
└── internal/
    ├── domain/
    │   ├── player.go                  # Player, NewPlayer, transitions (contract, availability, processing)
    │   ├── status.go                  # ContractStatus, Availability, ProcessingStatus, Position (+ParsePosition)
    │   ├── evaluation.go              # Report and the pure Evaluate function (the "processing")
    │   └── errors.go                  # sentinel errors
    ├── repository/
    │   ├── repository.go              # PlayerRepository interface
    │   └── memory.go                  # MemoryRepository (map + nextID, guarded by sync.RWMutex)
    ├── service/
    │   ├── player_service.go          # use cases; apply() = atomic Get -> domain method -> Update
    │   └── processing.go              # MarkQueued / StartProcessing / CompleteProcessing / ...
    ├── processing/
    │   └── pool.go                    # Pool: bounded queue, workers, contexts, ShutdownContext
    ├── api/
    │   └── handler.go                 # POST /players, GET /players/{id}
    └── server/
        └── server.go                  # HTTP server + ordered graceful shutdown
```

## How the HTTP API interacts with the worker pool

```
 client ── POST /players ──► handler ──► service.Register ──► (player, state Pending)
                                │
                                └──► pool.SubmitContext ──► bounded queue ──► worker ──► Evaluate ──► service
                                          │                                         (later, in the background)
 client ◄── 202 {"id":1} ◄────────────────┘ returns at once
 client ── GET /players/1 ──► handler ──► service.Get ──► current state / result
```

- The handler only **registers** the player and **hands its ID to the pool** (the same pool and bounded queue
  as in Checkpoint 2). It never evaluates anything itself and cannot bypass the pool.
- `Submit` never blocks. A full queue returns `ErrQueueFull`, which the handler turns into `503` + `Retry-After`.
- `net/http` runs each request in its own goroutine. The handlers share only the service and the pool, and
  both are safe for concurrent use (see *Synchronization* below).

## Cancellation and timeouts

Contexts are used in five places, each with one clear purpose:

| Where | Context | What it does |
|---|---|---|
| **Submission** | the HTTP request context, passed to `Pool.SubmitContext` | If the client is already gone, nothing is queued, and the handler deletes the just-created player (`408`). It covers **only the submission**. |
| **Task processing** | derived from the pool's **own** base context, never from a request | An accepted task is **not** cancelled when the client disconnects. |
| **Timeout of one task** | `context.WithTimeout(baseCtx, taskTimeout)` (flag `-task-timeout`) | The evaluator must stop when its context is done. The player becomes `Failed` with a reason that starts with `timeout:`. |
| **Shutdown** | a fresh `context.WithTimeout(Background, shutdownTimeout)` (flag `-shutdown-timeout`) | Bounds the whole graceful shutdown. When it expires, running tasks are cancelled (see below). |
| **HTTP server** | `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout` | Protect the server from slow or stuck clients. |

Rules that keep the state consistent:

- A cancelled, aborted or timed-out evaluation **never** ends as `Completed`. It ends as `Failed`
  (`timeout: ...` or `canceled: ...`), with no result.
- Every accepted task ends as `Completed` or `Failed`; none is left in `Queued` or `Processing`.
  After an abort, tasks still waiting in the queue are marked `Failed` without being evaluated.
- The pool's base context is **not** the signal context. Ctrl+C alone does not abort running tasks
  (it only starts the graceful shutdown). They are cancelled only when the shutdown deadline expires.
- No goroutine is left behind: the workers exit when the queue is closed and empty (or the pool is aborted),
  and one watcher goroutine closes `Done()` when they have all exited.
- The `Evaluator` contract: it **must** honour its context. Go cannot kill a goroutine from outside, so an
  evaluator that ignores the context cannot be stopped.

Note: the default evaluator (`domain.Evaluate`) is instant, so the timeout practically never triggers in a
normal run. It matters for slow evaluators, and the tests use blocking evaluators to prove the behaviour.

## Graceful shutdown

On SIGINT/SIGTERM (`signal.NotifyContext`) the server runs `shutdown`, all within `-shutdown-timeout`:

1. **`Pool.ShutdownContext`** closes the queue under the pool lock. From this moment `POST /players` answers
   `503` ("shutting down") and creates nothing. Tasks that were already accepted are **finished**, then the
   workers exit and the pool waits for them (`sync.WaitGroup`). While this runs, the HTTP server still answers
   `GET`, so clients can collect their results.
2. **`http.Server.Shutdown`** closes the listener and waits for requests that are still in flight.
3. `Serve` returns `nil`, and the process exits.

If the deadline expires first:

- running evaluations are cancelled through their contexts, and queued ones are marked `Failed`;
- `Serve` returns an error that wraps `ErrShutdownTimeout`; the program logs it and exits with a non-zero status;
- the HTTP server is closed forcefully. Completion of all accepted tasks is **not guaranteed** in this case.

A second Ctrl+C kills the process at once (the signal handler is released after the first one).

`Submit` and shutdown are safe to run concurrently: `Submit` holds a read lock while it checks the state and
sends, `Shutdown` takes the write lock to flip the state and close the channel. A send on a closed channel is
impossible, and calling shutdown more than once is safe.

## Domain model

A player has three **independent** state dimensions:

| Dimension | Values |
|---|---|
| `ContractStatus` | `Contracted`, `OnLoan`, `FreeAgent`, `Retired` |
| `Availability` | `Fit`, `Injured`, `Suspended` |
| `ProcessingStatus` | `Pending`, `Queued`, `Processing`, `Completed`, `Failed` |

So a player can be, for example, `OnLoan` **and** `Injured` **and** `Processing` at the same time.

### Transition rules (contract and availability)

| Method | Allowed when | Result |
|---|---|---|
| `Injure()` | not retired, `Fit` | `Injured` |
| `Recover()` | `Injured` | `Fit` |
| `Suspend()` | `Contracted`/`OnLoan`, `Fit` | `Suspended` |
| `EndSuspension()` | `Suspended` | `Fit` |
| `Loan(club)` | `Contracted`, club non-empty and not the owning club | `OnLoan` |
| `ReturnFromLoan()` | `OnLoan` | `Contracted` |
| `Release()` | `Contracted` | `FreeAgent` (club cleared, suspension cleared) |
| `Retire()` | `Contracted` or `FreeAgent` | `Retired` (final) |

Any violation returns an error wrapping `ErrInvalidTransition`. A failed transition never
changes the player. `CanPlay()` is true only when the player is `Fit` and `Contracted`/`OnLoan`.

### Processing lifecycle (`ProcessingStatus`)

```
Pending ──Submit──► Queued ──worker claims──► Processing ──► Completed (Report stored)
   ▲                  │                            └──────► Failed    (reason stored: error, timeout, cancellation)
   └──queue full──────┘
```

| Transition | Method | Who |
|---|---|---|
| `Pending → Queued` | `Enqueue` | `Submit` |
| `Queued → Pending` | `Dequeue` | `Submit`, only when the queue is full |
| `Queued → Processing` | `StartProcessing` | a worker (the *claim*) |
| `Processing → Completed` | `CompleteProcessing(report)` | the worker |
| `Processing → Failed` | `FailProcessing(reason)` | the worker (evaluator error, panic, timeout, cancellation) |

Every other combination returns `ErrInvalidTransition`. Submitting a player that is already `Queued`,
`Processing`, `Completed` or `Failed` is an error: **there is no reprocessing**.

### What is evaluated

`domain.Evaluate` computes a `Report` (rating 60–95 and an estimated market value in million EUR). The rating is
derived deterministically from the name and nation. The value depends on the position, and is reduced for
injured or suspended players and for free agents. **A retired player cannot be evaluated** (`Failed`).
`Evaluate` is a pure function, so workers run it without holding any lock.

### Errors

`ErrPlayerNotFound`, `ErrDuplicatePlayer`, `ErrInvalidTransition`, `ErrInvalidPlayer`, `ErrNotEvaluable` (domain);
`ErrQueueFull`, `ErrPoolNotStarted`, `ErrPoolStopped`, `ErrAlreadyStarted`, `ErrInvalidConfig`,
`ErrShutdownTimeout` (processing). They are wrapped with context using `%w`; use `errors.Is(err, ErrXxx)`.

## Synchronization of shared data

| Shared data | Protected by | Why |
|---|---|---|
| the `players` map and `nextID` | `MemoryRepository.mu` (`sync.RWMutex`) | A Go map must never be read and written concurrently, not even for different keys. `Add` does the duplicate check and the insert under one `Lock`. |
| read → change → write of one player | `PlayerService.mu` (`sync.Mutex`) in `apply` | The repository lock covers only single calls. Without this, a later `Update` could overwrite an earlier one (a lost update, which `-race` cannot see). |
| "only one worker per player" | `StartProcessing` is `Queued → Processing` inside `apply` | Only one caller can win the claim. |
| pool state and the queue channel | `Pool.mu` (`sync.RWMutex`) | A send on a closed channel is impossible (see *Graceful shutdown*). |
| live-worker counter | `sync/atomic` | Readable at any time without a lock. |

- Repository methods return **copies** (`domain.Player` by value), so callers cannot modify stored data.
- **No lock is held during an evaluation**: critical sections are a few field assignments.
- Lock order is always `Pool.mu → PlayerService.mu → MemoryRepository.mu`, and no lower layer calls a higher
  one, so there are no cycles and no deadlock.

## Tests

```bash
go test -race -count=1 ./...
```

Tests wait on channels and `WaitGroup`s; there are no `time.Sleep` calls used for synchronization.

| Package | What it covers |
|---|---|
| `internal/api` | creation (`202`), malformed JSON, empty body, wrong types, unknown fields, validation (`422`), duplicates (`409`), oversized body (`413`), allowed methods, retrieval, nonexistent player (`404`), failed player, **asynchronous processing through HTTP**, 50 **concurrent requests** over real connections, **full queue** (`503`, retry works), rejection after shutdown, **request-context cancellation** (cancelled before: nothing created; cancelled after acceptance: the task still completes) |
| `internal/processing` | CP2: startup, async processing, **overlapping evaluations** (a gate evaluator, no sleeps), full queue, shutdown. CP3: **task timeout** → `Failed`, `SubmitContext` with a cancelled context, an accepted task ignores the submit context, **`ShutdownContext`** (waits for accepted tasks; deadline/cancel aborts the pool, workers still terminate, no task left half-done), idempotent shutdown |
| `internal/server` | **graceful shutdown on a real listener** (submissions rejected during the drain, GET still works, accepted tasks finished, workers stopped, steps in order), **shutdown timeout** reported and tasks aborted, the pool is stopped if the HTTP server fails |
| `internal/repository`, `internal/service`, `internal/domain` | Checkpoint 1 and 2 tests, plus lost-update and "only one wins" tests under concurrency |

## Design decisions

- **Pointer receivers for transitions, value receivers for `CanPlay` and `String`.**
- **The repository returns values, not pointers.** Changes go through `Update` (or the service).
- **`List*` methods sort by ID.** Map iteration order in Go is random.
- **Sentinel errors + `%w`.** Layers add context while callers detect the cause with `errors.Is`.
- **Independent status dimensions instead of one enum.** The processing status is simply a third dimension.
- **The service depends on an interface**, so storage can be replaced without touching the service or the domain.
- **Reject instead of block on a full queue.** Simple, predictable, and a caller can never hang.
- **`POST /players` is all-or-nothing.** A rejected submission deletes the just-created player.
- **The pool's context is separate from request and signal contexts.** Disconnecting clients and Ctrl+C must not
  silently abort accepted work; only an expired shutdown deadline does.
- **Routing without Go 1.22 patterns.** `go.mod` says Go 1.21, where `"POST /players/{id}"` patterns are
  disabled, so the handler uses the plain `ServeMux` and checks methods itself.
- **Old APIs kept.** `Submit` and `Shutdown` still exist as thin wrappers over `SubmitContext` and
  `ShutdownContext`, so Checkpoint 2 code and tests are unchanged.
- **Known limit:** an evaluation works on a snapshot taken when the worker claims the player. If the
  player changes while it is being evaluated, the report reflects the state at claim time.
- **Known limit:** the data lives in memory only; it is lost when the process exits.
