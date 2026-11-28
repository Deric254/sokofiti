// Package ingest is the HTTP front door of the event log: validate, verify, append.
package ingest

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/event"
)

const maxBody = 64 << 10

type Handler struct {
	Keys event.Keyring
	Pub  bus.Publisher
	Log  *slog.Logger
	Now  func() time.Time
}

func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/events", h.post)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := h.Pub.Ping(r.Context()); err != nil {
			http.Error(w, "log unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func (h *Handler) post(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "content-type must be application/json")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, "body too large")
		} else {
			writeErr(w, http.StatusBadRequest, "unreadable body")
		}
		return
	}
	ev, err := event.Parse(raw, h.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.Keys.Verify(ev, raw); err != nil {
		h.Log.Warn("rejected event", "id", ev.ID, "key_id", ev.KeyID, "reason", "bad signature")
		writeErr(w, http.StatusUnauthorized, "signature verification failed")
		return
	}
	// Keyed by subject so every event about one entity lands on one partition, in order.
	if err := h.Pub.Publish(r.Context(), ev.Subject.ID, raw); err != nil {
		h.Log.Error("publish failed", "id", ev.ID, "err", err)
		writeErr(w, http.StatusServiceUnavailable, "event log unavailable; retry")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": ev.ID})
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
