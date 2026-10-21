package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// SystemActorID is the actor on events the platform itself emits.
const SystemActorID = "00000000-0000-4000-8000-000000000001"

type State interface {
	CaptureStatus(ctx context.Context, id string) (string, error)
	DuePending(ctx context.Context, now time.Time, limit int) ([]store.PendingCapture, error)
}

// Service connects the pipeline to the event log: capture.accepted in, capture.verified out.
type Service struct {
	Pipeline *Pipeline
	State    State
	Emitter  *emit.Emitter
	// Claim returns true if this replica may process the key now (a short distributed lock).
	Claim func(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Log   *slog.Logger
	Now   func() time.Time
}

// Handle is the bus.Handler for the events topic. It ignores every event type but capture.accepted.
func (s *Service) Handle(ctx context.Context, _, value []byte) error {
	e, err := event.Parse(value, s.Now())
	if err != nil {
		return bus.Permanent(err)
	}
	if e.Type != "capture.accepted" {
		return nil
	}
	var p struct {
		ImageKey string `json:"image_key"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil || p.ImageKey == "" {
		return bus.Permanent(fmt.Errorf("capture.accepted payload: %v", err))
	}
	// Redelivery after a crash must not pay for the same verification twice.
	if st, err := s.State.CaptureStatus(ctx, e.Subject.ID); err != nil {
		return err
	} else if st != "" && st != "accepted" {
		return nil
	}
	in := Input{CaptureID: e.Subject.ID, ImageKey: p.ImageKey}
	err = s.verify(ctx, in)
	if bus.IsPermanent(err) {
		// Retrying cannot help (image missing or corrupt). Tell the seller instead of leaving the
		// capture "being checked" forever; the cause is in the log.
		s.Log.Error("capture can never be processed", "capture", in.CaptureID, "err", err)
		return s.publish(ctx, in.CaptureID, s.Pipeline.Failed(in, ReasonProcessingError))
	}
	return err
}

func (s *Service) verify(ctx context.Context, in Input) error {
	out, err := s.Pipeline.Run(ctx, in)
	if err != nil {
		return err
	}
	return s.publish(ctx, in.CaptureID, out)
}

// publish appends the verdict for a capture to the log.
func (s *Service) publish(ctx context.Context, captureID string, out Outcome) error {
	var enrichment any
	if out.Enrichment != nil {
		enrichment = out.Enrichment
	}
	_, err := s.Emitter.Emit(ctx, "capture.verified", event.Actor{ID: SystemActorID, Role: "system"},
		event.Subject{ID: captureID, Type: "capture"}, map[string]any{
			"status": out.Status, "reasons": out.Reasons, "verification": out.Verification,
			"enrichment": enrichment, "attempts": out.Attempts, "next_retry_at": out.NextRetryAt})
	if err != nil {
		return fmt.Errorf("emit verdict: %w", err)
	}
	s.Log.Info("capture verified", "capture", captureID, "status", out.Status, "reasons", out.Reasons, "attempts", out.Attempts)
	return nil
}

// RetryDue re-runs captures whose provider outage retry time has come. It is safe to run on every
// replica: Claim ensures each capture is handled by one at a time.
func (s *Service) RetryDue(ctx context.Context) (int, error) {
	due, err := s.State.DuePending(ctx, s.Now(), 20)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, p := range due {
		if ok, err := s.Claim(ctx, "verify:"+p.ID, 10*time.Minute); err != nil || !ok {
			continue
		}
		in := Input{CaptureID: p.ID, ImageKey: p.ImageKey, Attempts: p.Attempts}
		err := s.verify(ctx, in)
		if err != nil {
			// A failing capture must not stay at the head of the queue and starve the rest: record
			// the failed attempt (backing off), or end it if it can never succeed.
			s.Log.Error("retry failed", "capture", p.ID, "err", err)
			out := s.Pipeline.Deferred(in, ReasonProcessingError)
			if bus.IsPermanent(err) {
				out = s.Pipeline.Failed(in, ReasonProcessingError)
			}
			err = s.publish(ctx, p.ID, out)
		}
		if err != nil {
			s.Log.Error("could not record retry outcome", "capture", p.ID, "err", err)
			continue
		}
		done++
	}
	return done, nil
}

// RunRetries polls RetryDue until ctx ends.
func (s *Service) RunRetries(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.RetryDue(ctx); err != nil && ctx.Err() == nil {
				s.Log.Error("retry scan failed", "err", err)
			}
		}
	}
}
