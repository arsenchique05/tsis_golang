// Package api is the HTTP layer (net/http only).
//
// Endpoints:
//
//	POST /players       create a player and queue it for evaluation -> 202 Accepted
//	GET  /players/{id}  current state and, when ready, the evaluation result
//
// Handlers never evaluate anything themselves. POST registers the player and
// hands the ID to the worker pool (the same pool and bounded queue as in
// Checkpoint 2), then answers at once; a worker does the evaluation later.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"footballers/internal/domain"
	"footballers/internal/processing"
	"footballers/internal/service"
)

// maxBodyBytes limits the request body so a client cannot make the server read
// an unbounded amount of data.
const maxBodyBytes = 1 << 20 // 1 MiB

// Handler holds the dependencies of the HTTP handlers. Both are safe for
// concurrent use, so net/http can run many handlers at the same time.
type Handler struct {
	svc  *service.PlayerService
	pool *processing.Pool
}

// NewHandler builds the router. It uses only the standard ServeMux and checks
// methods itself, so it works with any Go version that matches go.mod.
func NewHandler(svc *service.PlayerService, pool *processing.Pool) http.Handler {
	h := &Handler{svc: svc, pool: pool}
	mux := http.NewServeMux()
	mux.HandleFunc("/players", h.players)
	mux.HandleFunc("/players/", h.player)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	return mux
}

// --- JSON shapes ---

type createRequest struct {
	Name     string `json:"name"`
	Nation   string `json:"nation"`
	Position string `json:"position"` // GK, DEF, MID or FWD (case-insensitive)
	Club     string `json:"club"`     // empty means a free agent
}

type createResponse struct {
	ID     int    `json:"id"`
	Status string `json:"status"` // the state at acceptance: always "queued"
}

type resultResponse struct {
	Rating      int    `json:"rating"`
	MarketValue int    `json:"market_value_meur"`
	Summary     string `json:"summary"`
}

type playerResponse struct {
	ID           int             `json:"id"`
	Name         string          `json:"name"`
	Nation       string          `json:"nation"`
	Position     string          `json:"position"`
	Club         string          `json:"club,omitempty"`
	Contract     string          `json:"contract"`
	Availability string          `json:"availability"`
	Status       string          `json:"status"` // pending, queued, processing, completed, failed
	Result       *resultResponse `json:"result,omitempty"`
	Error        string          `json:"error,omitempty"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// --- handlers ---

// players handles /players. Only POST is allowed.
func (h *Handler) players(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	h.createPlayer(w, r)
}

// createPlayer implements POST /players.
//
// It is all-or-nothing: either the player is created AND accepted by the pool
// (202), or nothing is left behind (4xx/5xx). If the pool refuses the player
// (queue full, shutting down, request already cancelled) the just-created player
// is deleted again, so a client that gets 503 can simply retry.
func (h *Handler) createPlayer(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := decodeJSON(w, r, &req); err != nil {
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			writeError(w, http.StatusRequestEntityTooLarge, "request body is too large")
		case errors.Is(err, io.EOF):
			writeError(w, http.StatusBadRequest, "request body is empty")
		default:
			writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		}
		return
	}

	pos, err := domain.ParsePosition(req.Position)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	p, err := h.svc.Register(req.Name, req.Nation, pos, req.Club)
	switch {
	case errors.Is(err, domain.ErrInvalidPlayer):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	case errors.Is(err, domain.ErrDuplicatePlayer):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// r.Context() is passed for the SUBMISSION only. The pool runs the evaluation
	// under its own context, so a client that disconnects after the 202 cannot
	// cancel the task.
	if err := h.pool.SubmitContext(r.Context(), p.ID); err != nil {
		_ = h.svc.Delete(p.ID) // undo Register: nothing was accepted
		switch {
		case errors.Is(err, processing.ErrQueueFull):
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "task queue is full, retry later")
		case errors.Is(err, processing.ErrPoolStopped), errors.Is(err, processing.ErrPoolNotStarted):
			writeError(w, http.StatusServiceUnavailable, "service is shutting down and not accepting new tasks")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusRequestTimeout, "request was cancelled or timed out before the task was accepted")
		default:
			writeError(w, http.StatusInternalServerError, "internal error")
		}
		return
	}

	w.Header().Set("Location", "/players/"+strconv.Itoa(p.ID))
	writeJSON(w, http.StatusAccepted, createResponse{ID: p.ID, Status: "queued"})
}

// player handles /players/{id}. Only GET is allowed.
func (h *Handler) player(w http.ResponseWriter, r *http.Request) {
	idText := strings.TrimPrefix(r.URL.Path, "/players/")
	if idText == "" || strings.Contains(idText, "/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}

	id, err := strconv.Atoi(idText)
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "player id must be a positive integer")
		return
	}
	p, err := h.svc.Get(id)
	switch {
	case errors.Is(err, domain.ErrPlayerNotFound):
		writeError(w, http.StatusNotFound, "player not found")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal error")
	default:
		writeJSON(w, http.StatusOK, toPlayerResponse(p))
	}
}

// --- helpers ---

func toPlayerResponse(p domain.Player) playerResponse {
	resp := playerResponse{
		ID:           p.ID,
		Name:         p.Name,
		Nation:       p.Nation,
		Position:     p.Position.String(),
		Club:         p.Club,
		Contract:     p.Contract.String(),
		Availability: p.Availability.String(),
		Status:       strings.ToLower(p.Processing.String()),
	}
	switch p.Processing {
	case domain.Completed:
		resp.Result = &resultResponse{
			Rating:      p.Report.Rating,
			MarketValue: p.Report.MarketValue,
			Summary:     p.Report.Summary,
		}
	case domain.Failed:
		resp.Error = p.Failure
	}
	return resp
}

var errTrailingData = errors.New("request body must contain a single JSON object")

// decodeJSON reads exactly one JSON object from the body. Unknown fields,
// wrong types, malformed JSON, an empty body, extra data after the object and
// oversized bodies are all reported as errors.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		return errTrailingData
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status line is already sent, so an encoding error cannot be reported
	// to the client any more.
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}

func methodNotAllowed(w http.ResponseWriter, allowed string) {
	w.Header().Set("Allow", allowed)
	writeError(w, http.StatusMethodNotAllowed, "method not allowed; use "+allowed)
}
