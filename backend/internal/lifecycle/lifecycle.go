// Package lifecycle runs the periodic jobs that move listings through time. It only ever appends
// events; the materializer applies them like any other.
package lifecycle

import (
	"context"
	"log/slog"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
)

// SystemActorID is the actor on events the platform itself emits.
const SystemActorID = "00000000-0000-4000-8000-000000000001"

type State interface {
	DueExpiry(ctx context.Context, now time.Time, limit int) ([]string, error)
}

type Service struct {
	State   State
	Emitter *emit.Emitter
	// Claim returns true if this replica may handle the key now (a short distributed lock), so
	// several scheduler replicas never expire the same listing twice.
	Claim func(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Log   *slog.Logger
	Now   func() time.Time
}

// ExpireDue emits listing.expired for every published listing whose term has ended and returns how
// many it handled. A failure on one listing does not stop the others.
func (s *Service) ExpireDue(ctx context.Context) (int, error) {
	ids, err := s.State.DueExpiry(ctx, s.Now(), 100)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, id := range ids {
		if ok, err := s.Claim(ctx, "expire:"+id, 10*time.Minute); err != nil || !ok {
			continue
		}
		_, err := s.Emitter.Emit(ctx, "listing.expired", event.Actor{ID: SystemActorID, Role: "system"},
			event.Subject{ID: id, Type: "listing"}, map[string]string{"reason": "term_ended"})
		if err != nil {
			s.Log.Error("expire listing", "listing", id, "err", err)
			continue
		}
		done++
	}
	if done > 0 {
		s.Log.Info("listings expired", "count", done)
	}
	return done, nil
}

// Run calls ExpireDue every interval until ctx ends.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.ExpireDue(ctx); err != nil && ctx.Err() == nil {
				s.Log.Error("expiry scan failed", "err", err)
			}
		}
	}
}
