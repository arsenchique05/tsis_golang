package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"footballers/internal/domain"
	"footballers/internal/processing"
	"footballers/internal/repository"
	"footballers/internal/service"
)

// hangGuard is only a safety net: a bug becomes a failed test instead of a hung
// test run. Tests never use it to synchronize; they wait on channels.
const hangGuard = 5 * time.Second

// gate is an evaluator that lets a test decide when evaluations finish. Every
// evaluation announces itself on started and then blocks until open() (or until
// its context ends, as the Evaluator contract requires).
type gate struct {
	started chan int
	release chan struct{}
	once    sync.Once
}

func newGate() *gate {
	return &gate{started: make(chan int, 100), release: make(chan struct{})}
}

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

func (g *gate) waitStarted(t *testing.T) int {
	t.Helper()
	select {
	case id := <-g.started:
		return id
	case <-time.After(hangGuard):
		t.Fatal("timed out waiting for an evaluation to start")
		return 0
	}
}

// env is a complete application (service + running pool + HTTP handler).
type env struct {
	t    *testing.T
	svc  *service.PlayerService
	pool *processing.Pool
	h    http.Handler
	g    *gate // set by newGatedEnv
}

func newEnv(t *testing.T, workers, queue int, eval processing.Evaluator) *env {
	t.Helper()
	svc := service.NewPlayerService(repository.NewMemoryRepository())
	pool, err := processing.NewPool(svc, processing.Config{Workers: workers, QueueSize: queue, Evaluate: eval})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if err := pool.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(pool.Shutdown)
	return &env{t: t, svc: svc, pool: pool, h: NewHandler(svc, pool)}
}

// newGatedEnv uses the gate as evaluator and opens it on cleanup (before the
// pool's own cleanup, which waits for the workers), even if the test failed early.
func newGatedEnv(t *testing.T, workers, queue int) *env {
	t.Helper()
	g := newGate()
	e := newEnv(t, workers, queue, g.eval)
	e.g = g
	t.Cleanup(g.open)
	return e
}

func (e *env) do(method, path, body string) *httptest.ResponseRecorder {
	return e.doCtx(context.Background(), method, path, body)
}

func (e *env) doCtx(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// doWithin fails the test instead of hanging when the handler does not return.
func (e *env) doWithin(d time.Duration, method, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() { ch <- e.do(method, path, body) }()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(d):
		e.t.Fatalf("%s %s did not return within %v: the handler must not wait for processing", method, path, d)
		return nil
	}
}

func body(name string) string {
	return fmt.Sprintf(`{"name":%q,"nation":"Land","position":"MID","club":"Home FC"}`, name)
}

func decode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("response body %q is not valid JSON: %v", rec.Body.String(), err)
	}
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, want, strings.TrimSpace(rec.Body.String()))
	}
}

func wantJSON(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func wantErrorBody(t *testing.T, rec *httptest.ResponseRecorder, contains string) {
	t.Helper()
	wantJSON(t, rec)
	var e errorResponse
	decode(t, rec, &e)
	if e.Error == "" || !strings.Contains(e.Error, contains) {
		t.Errorf("error = %q, want it to contain %q", e.Error, contains)
	}
}

// 1 + 5. Successful creation: status code, headers, body.
func TestCreatePlayerAccepted(t *testing.T) {
	e := newEnv(t, 2, 4, nil)

	rec := e.do(http.MethodPost, "/players", `{"name":"Lionel Messi","nation":"Argentina","position":"fwd","club":"Inter Miami"}`)
	wantStatus(t, rec, http.StatusAccepted)
	wantJSON(t, rec)
	if loc := rec.Header().Get("Location"); loc != "/players/1" {
		t.Errorf("Location = %q, want /players/1", loc)
	}
	var got createResponse
	decode(t, rec, &got)
	if got.ID != 1 || got.Status != "queued" {
		t.Errorf("response = %+v, want id 1, status queued", got)
	}

	second := e.do(http.MethodPost, "/players", body("Another"))
	wantStatus(t, second, http.StatusAccepted)
	var got2 createResponse
	decode(t, second, &got2)
	if got2.ID == got.ID {
		t.Errorf("ids must be unique, both are %d", got.ID)
	}
}

// 6. The handler returns without waiting for the evaluation; a worker of the
// pool does it later, and the result shows up in GET.
func TestHTTPIntegrationWithAsyncProcessing(t *testing.T) {
	e := newGatedEnv(t, 2, 4) // the gate is closed: no evaluation can finish yet

	// If the handler evaluated the player itself, or waited for a worker, it
	// could not return while the gate is closed.
	rec := e.doWithin(hangGuard, http.MethodPost, "/players", body("Async"))
	wantStatus(t, rec, http.StatusAccepted)
	var created createResponse
	decode(t, rec, &created)

	e.g.waitStarted(t) // a pool worker picked it up
	get := e.do(http.MethodGet, "/players/1", "")
	wantStatus(t, get, http.StatusOK)
	var mid playerResponse
	decode(t, get, &mid)
	if mid.Status != "processing" || mid.Result != nil {
		t.Errorf("while the evaluation is running: status = %q, result = %+v; want processing and no result", mid.Status, mid.Result)
	}

	e.g.open()
	e.pool.Shutdown() // returns when every accepted task is finished
	get = e.do(http.MethodGet, "/players/1", "")
	wantStatus(t, get, http.StatusOK)
	var done playerResponse
	decode(t, get, &done)

	stored, err := e.svc.Get(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := domain.Evaluate(stored)
	if done.Status != "completed" || done.Result == nil {
		t.Fatalf("after processing: status = %q, result = %+v; want completed with a result", done.Status, done.Result)
	}
	if done.Result.Rating != want.Rating || done.Result.MarketValue != want.MarketValue || done.Result.Summary != want.Summary {
		t.Errorf("result = %+v, want %+v", *done.Result, want)
	}
}

// 2. Invalid input and malformed JSON: right status, JSON error, nothing is created.
func TestCreatePlayerInvalidInput(t *testing.T) {
	valid := `"name":"A","nation":"B","position":"GK"`
	tests := []struct {
		name         string
		body         string
		wantStatus   int
		wantContains string
	}{
		{"truncated JSON", `{"name":`, http.StatusBadRequest, "invalid JSON"},
		{"not JSON", `hello`, http.StatusBadRequest, "invalid JSON"},
		{"empty body", ``, http.StatusBadRequest, "empty"},
		{"JSON array", `[]`, http.StatusBadRequest, "invalid JSON"},
		{"unknown field", `{` + valid + `,"age":3}`, http.StatusBadRequest, "unknown field"},
		{"wrong field type", `{"name":123,"nation":"B","position":"GK"}`, http.StatusBadRequest, "invalid JSON"},
		{"two JSON objects", `{` + valid + `}{` + valid + `}`, http.StatusBadRequest, "single JSON object"},
		{"empty name", `{"name":"  ","nation":"B","position":"GK"}`, http.StatusUnprocessableEntity, "name"},
		{"missing nation", `{"name":"A","position":"GK"}`, http.StatusUnprocessableEntity, "nation"},
		{"missing position", `{"name":"A","nation":"B"}`, http.StatusUnprocessableEntity, "position"},
		{"unknown position", `{"name":"A","nation":"B","position":"king"}`, http.StatusUnprocessableEntity, "position"},
		{"body too large", `{"name":"` + strings.Repeat("a", 2<<20) + `"}`, http.StatusRequestEntityTooLarge, "too large"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, 2, 4, nil)
			rec := e.do(http.MethodPost, "/players", tt.body)
			wantStatus(t, rec, tt.wantStatus)
			wantErrorBody(t, rec, tt.wantContains)

			// A rejected request must leave nothing behind.
			wantStatus(t, e.do(http.MethodGet, "/players/1", ""), http.StatusNotFound)
		})
	}
}

func TestCreateDuplicatePlayer(t *testing.T) {
	e := newEnv(t, 2, 4, nil)
	wantStatus(t, e.do(http.MethodPost, "/players", body("Twin")), http.StatusAccepted)

	rec := e.do(http.MethodPost, "/players", strings.ToUpper(body("Twin")))
	wantStatus(t, rec, http.StatusConflict)
	wantErrorBody(t, rec, "already exists")
}

// 5. Methods and paths.
func TestMethodsAndPaths(t *testing.T) {
	tests := []struct {
		method, path string
		wantStatus   int
		wantAllow    string
	}{
		{http.MethodGet, "/players", http.StatusMethodNotAllowed, "POST"},
		{http.MethodPut, "/players", http.StatusMethodNotAllowed, "POST"},
		{http.MethodDelete, "/players/1", http.StatusMethodNotAllowed, "GET"},
		{http.MethodPost, "/players/1", http.StatusMethodNotAllowed, "GET"},
		{http.MethodGet, "/players/", http.StatusNotFound, ""},
		{http.MethodGet, "/players/1/extra", http.StatusNotFound, ""},
		{http.MethodGet, "/nothing", http.StatusNotFound, ""},
		{http.MethodGet, "/", http.StatusNotFound, ""},
		{http.MethodGet, "/players/abc", http.StatusBadRequest, ""},
		{http.MethodGet, "/players/0", http.StatusBadRequest, ""},
		{http.MethodGet, "/players/-5", http.StatusBadRequest, ""},
	}
	e := newEnv(t, 2, 4, nil)
	for _, tt := range tests {
		rec := e.do(tt.method, tt.path, "")
		if rec.Code != tt.wantStatus {
			t.Errorf("%s %s: status = %d, want %d", tt.method, tt.path, rec.Code, tt.wantStatus)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s %s: Content-Type = %q, want application/json", tt.method, tt.path, ct)
		}
		if got := rec.Header().Get("Allow"); got != tt.wantAllow {
			t.Errorf("%s %s: Allow = %q, want %q", tt.method, tt.path, got, tt.wantAllow)
		}
	}
}

// 3 + 5. Retrieval of an existing player: all fields.
func TestGetExistingPlayer(t *testing.T) {
	e := newEnv(t, 2, 4, nil)
	wantStatus(t, e.do(http.MethodPost, "/players", `{"name":"Kylian Mbappe","nation":"France","position":"FWD","club":"Real Madrid"}`), http.StatusAccepted)
	e.pool.Shutdown()

	rec := e.do(http.MethodGet, "/players/1", "")
	wantStatus(t, rec, http.StatusOK)
	wantJSON(t, rec)
	var got playerResponse
	decode(t, rec, &got)

	want, _ := domain.Evaluate(domain.Player{
		Name: "Kylian Mbappe", Nation: "France", Position: domain.FWD,
		Contract: domain.Contracted, Availability: domain.Fit, Club: "Real Madrid",
	})
	if got.ID != 1 || got.Name != "Kylian Mbappe" || got.Nation != "France" || got.Position != "FWD" ||
		got.Club != "Real Madrid" || got.Contract != "Contracted" || got.Availability != "Fit" {
		t.Errorf("player fields are wrong: %+v", got)
	}
	if got.Status != "completed" || got.Error != "" {
		t.Errorf("status = %q, error = %q; want completed and no error", got.Status, got.Error)
	}
	if got.Result == nil || got.Result.Rating != want.Rating || got.Result.MarketValue != want.MarketValue {
		t.Errorf("result = %+v, want rating %d and value %d", got.Result, want.Rating, want.MarketValue)
	}
}

// 4. Retrieval of a nonexistent player.
func TestGetNonexistentPlayer(t *testing.T) {
	e := newEnv(t, 2, 4, nil)
	rec := e.do(http.MethodGet, "/players/42", "")
	wantStatus(t, rec, http.StatusNotFound)
	wantErrorBody(t, rec, "not found")
}

// A failed evaluation is reported as failed, with the reason and no result.
func TestGetFailedPlayer(t *testing.T) {
	eval := func(context.Context, domain.Player) (domain.Report, error) {
		return domain.Report{}, errors.New("boom: scouting data unavailable")
	}
	e := newEnv(t, 2, 4, eval)
	wantStatus(t, e.do(http.MethodPost, "/players", body("Unlucky")), http.StatusAccepted)
	e.pool.Shutdown()

	rec := e.do(http.MethodGet, "/players/1", "")
	wantStatus(t, rec, http.StatusOK)
	var got playerResponse
	decode(t, rec, &got)
	if got.Status != "failed" || !strings.Contains(got.Error, "boom") {
		t.Errorf("status = %q, error = %q; want failed with the reason", got.Status, got.Error)
	}
	if strings.Contains(rec.Body.String(), `"result"`) {
		t.Errorf("a failed task must not have a result: %s", rec.Body.String())
	}
}

// 7. Many concurrent requests (real HTTP connections): unique ids, correct
// results, no data race (run with -race), readers running at the same time.
func TestConcurrentRequests(t *testing.T) {
	const n = 50
	e := newEnv(t, 4, 100, nil)
	srv := httptest.NewServer(e.h)
	defer srv.Close()

	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				resp, err := http.Get(srv.URL + "/players/1")
				if err != nil {
					t.Errorf("GET: %v", err)
					return
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
					t.Errorf("GET status = %d, want 200 or 404", resp.StatusCode)
					return
				}
			}
		}()
	}

	ids := make([]int, n) // each goroutine writes only its own element
	var writers sync.WaitGroup
	for i := 0; i < n; i++ {
		i := i
		writers.Add(1)
		go func() {
			defer writers.Done()
			resp, err := http.Post(srv.URL+"/players", "application/json", strings.NewReader(body(fmt.Sprintf("Player-%d", i))))
			if err != nil {
				t.Errorf("POST %d: %v", i, err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusAccepted {
				t.Errorf("POST %d: status = %d, want 202", i, resp.StatusCode)
				return
			}
			var c createResponse
			if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
				t.Errorf("POST %d: %v", i, err)
				return
			}
			ids[i] = c.ID
		}()
	}
	writers.Wait()
	e.pool.Shutdown()
	close(stop)
	readers.Wait()

	seen := map[int]bool{}
	for i, id := range ids {
		if id < 1 || id > n || seen[id] {
			t.Fatalf("request %d got a bad or duplicate id %d", i, id)
		}
		seen[id] = true
		p, err := e.svc.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if p.Name != fmt.Sprintf("Player-%d", i) {
			t.Errorf("id %d belongs to %q, want Player-%d", id, p.Name, i)
		}
		want, _ := domain.Evaluate(p)
		if p.Processing != domain.Completed || p.Report != want {
			t.Errorf("player %d: Processing = %v, Report = %+v; want Completed with %+v", id, p.Processing, p.Report, want)
		}
	}
}

// 8. A full queue is answered with 503 + Retry-After; the rejected player is
// not left behind (so the same request can simply be retried).
func TestFullQueue(t *testing.T) {
	e := newGatedEnv(t, 2, 2)

	for i := 0; i < 2; i++ { // occupy both workers
		wantStatus(t, e.do(http.MethodPost, "/players", body(fmt.Sprintf("Busy-%d", i))), http.StatusAccepted)
	}
	e.g.waitStarted(t)
	e.g.waitStarted(t)
	for i := 0; i < 2; i++ { // fill the queue (capacity 2)
		wantStatus(t, e.do(http.MethodPost, "/players", body(fmt.Sprintf("Waiting-%d", i))), http.StatusAccepted)
	}

	rec := e.do(http.MethodPost, "/players", body("Overflow"))
	wantStatus(t, rec, http.StatusServiceUnavailable)
	wantErrorBody(t, rec, "queue is full")
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1", got)
	}
	wantStatus(t, e.do(http.MethodGet, "/players/5", ""), http.StatusNotFound) // nothing was left behind

	// Free the workers; retrying the very same request now succeeds. (It could
	// not if the rejected player had been kept: that would be a 409 duplicate.)
	e.g.open()
	deadline := time.Now().Add(hangGuard)
	var retryID int
	for retryID == 0 {
		rec := e.do(http.MethodPost, "/players", body("Overflow"))
		switch rec.Code {
		case http.StatusAccepted:
			var c createResponse
			decode(t, rec, &c)
			retryID = c.ID
		case http.StatusServiceUnavailable: // the queue has not drained yet: try again
			if time.Now().After(deadline) {
				t.Fatal("the queue never drained")
			}
		default:
			t.Fatalf("retry: status = %d, want 202 or 503 (body: %s)", rec.Code, rec.Body.String())
		}
	}
	e.pool.Shutdown()

	// Ids 1-4 were accepted at first, retryID at the end. Every id in between
	// belonged to a rejected attempt and must have been deleted again.
	if retryID <= 4 {
		t.Fatalf("retry id = %d, want an id after the first four", retryID)
	}
	for id := 1; id <= retryID; id++ {
		p, err := e.svc.Get(id)
		if id <= 4 || id == retryID {
			if err != nil || p.Processing != domain.Completed {
				t.Errorf("player %d: %+v, %v; want Completed", id, p, err)
			}
		} else if !errors.Is(err, domain.ErrPlayerNotFound) {
			t.Errorf("rejected player %d must not exist, Get err = %v", id, err)
		}
	}
}

// 12. After shutdown has begun, POST is rejected with 503 and creates nothing,
// while GET keeps working for the players that were accepted before.
func TestSubmissionsRejectedAfterShutdown(t *testing.T) {
	e := newEnv(t, 2, 4, nil)
	wantStatus(t, e.do(http.MethodPost, "/players", body("Before")), http.StatusAccepted)
	e.pool.Shutdown()

	rec := e.do(http.MethodPost, "/players", body("After"))
	wantStatus(t, rec, http.StatusServiceUnavailable)
	wantErrorBody(t, rec, "shutting down")
	wantStatus(t, e.do(http.MethodGet, "/players/2", ""), http.StatusNotFound)

	get := e.do(http.MethodGet, "/players/1", "")
	wantStatus(t, get, http.StatusOK)
	var got playerResponse
	decode(t, get, &got)
	if got.Status != "completed" {
		t.Errorf("accepted player status = %q, want completed", got.Status)
	}
}

// 9. Context behaviour at the HTTP boundary.
func TestRequestContext(t *testing.T) {
	t.Run("cancelled before submission: rejected, nothing created", func(t *testing.T) {
		e := newEnv(t, 2, 4, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		rec := e.doCtx(ctx, http.MethodPost, "/players", body("Ghost"))
		wantStatus(t, rec, http.StatusRequestTimeout)
		wantErrorBody(t, rec, "cancelled")
		wantStatus(t, e.do(http.MethodGet, "/players/1", ""), http.StatusNotFound)
	})

	t.Run("cancelled after acceptance: the task is NOT cancelled", func(t *testing.T) {
		e := newGatedEnv(t, 2, 4)
		ctx, cancel := context.WithCancel(context.Background())

		wantStatus(t, e.doCtx(ctx, http.MethodPost, "/players", body("Survivor")), http.StatusAccepted)
		e.g.waitStarted(t) // evaluation running
		cancel()           // the client is gone

		e.g.open()
		e.pool.Shutdown()
		var got playerResponse
		rec := e.do(http.MethodGet, "/players/1", "")
		decode(t, rec, &got)
		if got.Status != "completed" {
			t.Errorf("status = %q (%s), want completed: the request context must not cancel an accepted task", got.Status, got.Error)
		}
	})
}
