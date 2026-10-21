package emit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

// Emitter signs events and appends them to the log through the ingest service.
type Emitter struct {
	URL    string // e.g. http://ingest:8080
	Key    ed25519.PrivateKey
	KeyID  string
	Client *http.Client
	Now    func() time.Time
}

// Emit sends one event and returns its id. The event is built once and retried as-is,
// so retries are idempotent (the materializer dedupes by id).
func (e *Emitter) Emit(ctx context.Context, typ string, actor event.Actor, subject event.Subject, payload any, opts ...event.Option) (string, error) {
	id, raw, err := event.Build(e.Key, e.KeyID, typ, actor, subject, payload, e.Now(), opts...)
	if err != nil {
		return "", err
	}
	var last error
	for attempt, backoff := 0, 100*time.Millisecond; attempt < 3; attempt, backoff = attempt+1, backoff*2 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(backoff):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL+"/v1/events", bytes.NewReader(raw))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := e.Client.Do(req)
		if err != nil {
			last = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusAccepted:
			return id, nil
		case resp.StatusCode >= 500:
			last = fmt.Errorf("ingest returned %d", resp.StatusCode)
		default: // our own event was rejected: a bug, not something retrying can fix
			return "", fmt.Errorf("ingest rejected %s: %d %s", typ, resp.StatusCode, bytes.TrimSpace(body))
		}
	}
	return "", fmt.Errorf("emit %s: %w", typ, last)
}
