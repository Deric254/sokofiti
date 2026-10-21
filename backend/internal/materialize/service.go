package materialize

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/event"
)

// Applier folds an event into state, reporting whether it was new.
type Applier interface {
	Apply(ctx context.Context, e event.Event) (bool, error)
}

// Handler adapts an Applier to a bus.Handler. Events already validated and signature-checked
// at ingest are re-validated structurally here: the log is untrusted input to derived state.
func Handler(a Applier, log *slog.Logger, now func() time.Time) bus.Handler {
	return func(ctx context.Context, _, value []byte) error {
		e, err := event.Parse(value, now())
		if err != nil {
			return bus.Permanent(err)
		}
		applied, err := a.Apply(ctx, e)
		switch {
		case err == nil:
			log.Debug("event", "id", e.ID, "type", e.Type, "applied", applied)
			return nil
		case isPayloadError(err):
			return bus.Permanent(err)
		default:
			return err
		}
	}
}

func isPayloadError(err error) bool {
	var pe *PayloadError
	return errors.As(err, &pe)
}

// ErrNotFound is returned by a Getter when no row matches.
var ErrNotFound = errors.New("not found")

// Getter reads one derived row as JSON.
type Getter interface {
	Get(ctx context.Context, table, id string) (json.RawMessage, error)
}

// API is the internal read surface for derived state, guarded by a static bearer token.
type API struct {
	Store Getter
	Token string
	Ready func(context.Context) error
}

func (a *API) Routes() http.Handler {
	mux := http.NewServeMux()
	for _, t := range []string{"users", "sellers", "listings"} {
		table := t
		mux.HandleFunc("GET /v1/state/"+table+"/{id}", a.auth(func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if !validUUID(id) {
				http.Error(w, `{"error":"id must be a uuid"}`, http.StatusBadRequest)
				return
			}
			row, err := a.Store.Get(r.Context(), table, id)
			switch {
			case errors.Is(err, ErrNotFound):
				http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			case err != nil:
				http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(row)
			}
		}))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.Ready(r.Context()); err != nil {
			http.Error(w, "db unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func (a *API) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(a.Token)) != 1 {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}
