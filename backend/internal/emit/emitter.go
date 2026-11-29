// Package emit signs events and delivers them with exactly-once effects.
//
// Delivery is a transactional outbox. Emit builds and signs the event, then ONE database transaction applies
// it to state (so the caller can read its own write immediately) and records it in the outbox. A Relay
// publishes outbox rows to the log through the ingest service, in order, and marks them sent. Every hop is
// at-least-once and every consumer dedupes on the event id, so the effect happens once even across crashes.
package emit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// Outbox is the database side of the emitter (implemented by *store.Store).
type Outbox interface {
	ApplyAndEnqueue(ctx context.Context, e event.Event, raw []byte) (bool, error)
}

// ErrRejected means the event can never be applied (for example a sign-up for a phone number that already
// has an account). Nothing was written and nothing will be published.
var ErrRejected = errors.New("event rejected")

// Emitter signs events and commits them, with their state change, to the outbox.
type Emitter struct {
	Outbox Outbox
	Key    ed25519.PrivateKey
	KeyID  string
	Now    func() time.Time
	// OnCommit, if set, is called after a commit so a Relay in this process publishes without waiting for its poll.
	OnCommit func()
}

// Emit commits one event and returns its id. Pass event.WithID(event.DeterministicID(...)) to make the
// command idempotent: emitting the same fact again changes nothing and returns the same id.
func (e *Emitter) Emit(ctx context.Context, typ string, actor event.Actor, subject event.Subject, payload any, opts ...event.Option) (string, error) {
	if e.Outbox == nil {
		return "", errors.New("emit: no outbox configured")
	}
	id, raw, err := event.Build(e.Key, e.KeyID, typ, actor, subject, payload, e.Now(), opts...)
	if err != nil {
		return "", err
	}
	ev, err := event.Parse(raw, e.Now())
	if err != nil {
		return "", fmt.Errorf("emit %s: %w", typ, err)
	}
	if _, err := e.Outbox.ApplyAndEnqueue(ctx, ev, raw); err != nil {
		var pe *materialize.PayloadError
		if errors.As(err, &pe) {
			return "", fmt.Errorf("%w: %s: %v", ErrRejected, typ, err)
		}
		return "", fmt.Errorf("emit %s: %w", typ, err)
	}
	if e.OnCommit != nil {
		e.OnCommit()
	}
	return id, nil
}

// errRefused marks a permanent rejection by ingest (our own signed event was refused: a bug, not an outage).
var errRefused = errors.New("ingest refused the event")

// Relay publishes outbox rows to the ingest service.
type Relay struct {
	Store  *store.Store
	URL    string // e.g. http://ingest:8080
	Client *http.Client
	Poll   time.Duration // fallback poll interval; default 500ms
	Log    interface{ Error(string, ...any) }
	// AfterPublish runs after the log acknowledged a row and before it is marked sent. Only crash tests set it.
	AfterPublish func()
	wake         chan struct{}
}

// Wake asks the relay to run now. Safe to call from any goroutine, never blocks.
func (r *Relay) Wake() {
	if r.wake == nil {
		return
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Init prepares the wake channel; call before Run and before handing Wake to an Emitter.
func (r *Relay) Init() *Relay {
	if r.wake == nil {
		r.wake = make(chan struct{}, 1)
	}
	return r
}

// Run publishes until ctx ends. Only one Relay in the whole deployment publishes at a time (a database
// advisory lock); the others wait and take over if it dies.
func (r *Relay) Run(ctx context.Context) error {
	r.Init()
	poll := r.Poll
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	lastPrune := time.Now()
	for {
		release, ok, err := r.Store.RelayLock(ctx)
		if err == nil && ok {
			r.leader(ctx, poll, &lastPrune)
			release()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (r *Relay) leader(ctx context.Context, poll time.Duration, lastPrune *time.Time) {
	for ctx.Err() == nil {
		n, err := r.DrainOnce(ctx)
		if err != nil && r.Log != nil {
			r.Log.Error("outbox relay", "err", err)
		}
		if time.Since(*lastPrune) > time.Hour {
			_, _ = r.Store.OutboxPrune(ctx, 7*24*time.Hour)
			*lastPrune = time.Now()
		}
		if n > 0 && err == nil {
			continue // more may be waiting
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		case <-time.After(poll):
		}
	}
}

// DrainOnce publishes up to one batch, in order, stopping at the first failure so order is never inverted.
func (r *Relay) DrainOnce(ctx context.Context) (int, error) {
	rows, err := r.Store.OutboxPending(ctx, 100)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, row := range rows {
		if err := r.post(ctx, row.Payload); err != nil {
			if errors.Is(err, errRefused) {
				// Retrying cannot help and waiting would block every event behind it: park it, loudly
				// (sokotool invariants reports dead rows), and keep going.
				_ = r.Store.OutboxMarkDead(ctx, row.Seq, err.Error())
				if r.Log != nil {
					r.Log.Error("outbox event refused by ingest; parked", "id", row.ID, "err", err)
				}
				continue
			}
			_ = r.Store.OutboxMarkFailed(ctx, row.Seq, err.Error())
			return sent, fmt.Errorf("publish %s: %w", row.ID, err)
		}
		// A crash right here re-publishes this row on restart. That is safe: consumers dedupe on the event id.
		if r.AfterPublish != nil {
			r.AfterPublish()
		}
		if err := r.Store.OutboxMarkSent(ctx, row.Seq); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

func (r *Relay) post(ctx context.Context, raw []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL+"/v1/events", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.Client.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusAccepted:
		return nil
	case resp.StatusCode >= 500:
		return fmt.Errorf("ingest returned %d", resp.StatusCode)
	default:
		return fmt.Errorf("%w: %d %s", errRefused, resp.StatusCode, bytes.TrimSpace(body))
	}
}

// Start builds the production Emitter and runs its Relay until ctx ends. Every service that emits events
// calls this once; only one relay in the deployment publishes at a time, the others stand by.
func Start(ctx context.Context, st *store.Store, ingestURL string, key ed25519.PrivateKey, keyID string, log interface{ Error(string, ...any) }) *Emitter {
	relay := (&Relay{Store: st, URL: ingestURL, Client: &http.Client{Timeout: 5 * time.Second}, Log: log}).Init()
	go func() { _ = relay.Run(ctx) }()
	return &Emitter{Outbox: st, Key: key, KeyID: keyID, Now: time.Now, OnCommit: relay.Wake}
}
