// Package verify runs the Week 4 checks on an accepted capture and produces a single verdict:
// screen-recapture forensics, object-consistency, and LLM enrichment, in the order that spends
// the least money first.
package verify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"log/slog"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/blob"
	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/enrich"
	"github.com/dericbi/sokofiti/backend/internal/llm"
	"github.com/dericbi/sokofiti/backend/internal/vision"
)

const (
	StatusVerified = "verified"
	StatusReview   = "review"
	StatusRejected = "rejected"
	StatusPending  = "pending_enrichment"
	StatusFailed   = "enrichment_failed"

	// RetryEvery and MaxAttempts implement the spec's fallback: retry every 5 minutes for 1 hour,
	// then mark the enrichment failed.
	RetryEvery  = 5 * time.Minute
	MaxAttempts = 12

	// ModelRejectScore: the trained classifier may reject outright above this probability (spec 1.2).
	ModelRejectScore = 0.7
	// ModelReviewScore: between this and ModelRejectScore the listing goes to human review.
	ModelReviewScore = 0.5
)

// Reason codes explain a non-verified outcome. They are stable: apps and moderators branch on them.
const (
	ReasonScreenRecapture  = "screen_recapture"
	ReasonPossibleScreen   = "possible_screen_recapture"
	ReasonCategoryMismatch = "category_mismatch"
	ReasonNoObject         = "no_object_detected"
	ReasonInconclusive     = "object_inconclusive"
	ReasonLowConfidence    = "low_confidence"
	ReasonUnparseable      = "enrichment_unparseable"
	ReasonProvidersDown    = "llm_unavailable"
	ReasonProvidersRefused = "llm_refused"
	ReasonRunnerDown       = "model_runner_unavailable"
	ReasonProcessingError  = "processing_error"
)

type Input struct {
	CaptureID string
	ImageKey  string
	Attempts  int // failed verification attempts so far
}

type Outcome struct {
	Status       string
	Reasons      []string
	Verification map[string]any
	Enrichment   *enrich.Result
	Attempts     int
	NextRetryAt  *time.Time
}

type Pipeline struct {
	Blobs      blob.Store
	Runner     vision.Runner // nil disables the model-based checks
	Enricher   enrich.Completer
	ClassNames []string // detector class names; nil disables object-consistency
	Log        *slog.Logger
	Now        func() time.Time
}

// Run produces the verdict for one capture. It returns an error only for failures that should be
// retried by the caller (storage hiccups); dependency outages become a pending Outcome instead.
func (p *Pipeline) Run(ctx context.Context, in Input) (Outcome, error) {
	started := p.Now()
	data, err := p.Blobs.Get(ctx, in.ImageKey)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return Outcome{}, bus.Permanent(fmt.Errorf("capture image missing: %w", err))
		}
		return Outcome{}, err
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return Outcome{}, bus.Permanent(fmt.Errorf("stored capture is not a decodable jpeg: %w", err))
	}
	v := map[string]any{}
	timing := map[string]int64{}
	lap := func(name string, from time.Time) { timing[name] = p.Now().Sub(from).Milliseconds() }

	// 1. Screen-recapture forensics (cheap, local, runs on every capture).
	t := p.Now()
	heur := vision.HeuristicMoire(img)
	moire := map[string]any{"heuristic": heur}
	var modelScore *float64
	if p.Runner != nil {
		switch s, err := vision.ModelMoire(ctx, p.Runner, img); {
		case err == nil:
			modelScore = &s
			moire["model"] = map[string]any{"status": "ok", "score": s}
		case errors.Is(err, vision.ErrModelMissing):
			moire["model"] = map[string]any{"status": "skipped"}
		case ctx.Err() != nil:
			return Outcome{}, ctx.Err()
		default:
			p.Log.Warn("moire model runner failed", "err", err)
			return p.pending(in, v, ReasonRunnerDown, timing, started), nil
		}
	}
	v["moire"] = moire
	lap("moire", t)

	// A confident trained model can reject before any paid call is made.
	if modelScore != nil && *modelScore > ModelRejectScore {
		return p.finish(in, v, StatusRejected, []string{ReasonScreenRecapture}, nil, timing, started), nil
	}
	var reasons []string
	if (modelScore != nil && *modelScore > ModelReviewScore) || heur.Score >= vision.HeuristicReviewThreshold {
		reasons = append(reasons, ReasonPossibleScreen) // the heuristic can only ever send to review
	}

	// 2. Object detection.
	var dets []vision.Detection
	detected := false
	t = p.Now()
	if p.Runner != nil && p.ClassNames != nil {
		switch d, err := vision.Detect(ctx, p.Runner, img, p.ClassNames); {
		case err == nil:
			dets, detected = d, true
			v["yolo"] = map[string]any{"status": "ok", "detections": d}
		case errors.Is(err, vision.ErrModelMissing):
			v["yolo"] = map[string]any{"status": "skipped"}
		case ctx.Err() != nil:
			return Outcome{}, ctx.Err()
		default:
			p.Log.Warn("detector runner failed", "err", err)
			return p.pending(in, v, ReasonRunnerDown, timing, started), nil
		}
	}
	lap("yolo", t)

	// 3. LLM enrichment, with the detections as context.
	t = p.Now()
	res, err := enrich.Run(ctx, p.Enricher, data, vision.DetectionsJSON(dets))
	lap("enrichment", t)
	switch {
	case err == nil:
	case errors.Is(err, enrich.ErrUnparseable):
		reasons = append(reasons, ReasonUnparseable)
		return p.finish(in, v, StatusReview, reasons, nil, timing, started), nil
	case ctx.Err() != nil:
		return Outcome{}, ctx.Err()
	case llm.IsTransient(err):
		p.Log.Warn("llm providers unavailable", "err", err, "attempts", in.Attempts+1)
		return p.pending(in, v, ReasonProvidersDown, timing, started), nil
	default:
		var ce *llm.ChainError
		if errors.As(err, &ce) {
			p.Log.Error("every llm provider refused the request", "err", err)
			return p.finish(in, v, StatusFailed, []string{ReasonProvidersRefused}, nil, timing, started), nil
		}
		return Outcome{}, err // e.g. the image could not be prepared
	}
	v["vision_response"] = res

	// 4. Consistency between what the detector sees and what the LLM says it is.
	if detected {
		c := vision.CheckConsistency(dets, res.Category)
		v["consistency"] = c
		switch c.Result {
		case "category_mismatch":
			reasons = append(reasons, ReasonCategoryMismatch)
		case "no_object_detected":
			reasons = append(reasons, ReasonNoObject)
		case "object_inconclusive":
			reasons = append(reasons, ReasonInconclusive)
		}
	}
	if res.NeedsReview() {
		reasons = append(reasons, ReasonLowConfidence)
	}
	status := StatusVerified
	if len(reasons) > 0 {
		status = StatusReview
	}
	return p.finish(in, v, status, reasons, &res, timing, started), nil
}

func (p *Pipeline) finish(in Input, v map[string]any, status string, reasons []string, res *enrich.Result, timing map[string]int64, started time.Time) Outcome {
	timing["total"] = p.Now().Sub(started).Milliseconds()
	v["timings_ms"] = timing
	v["decision"] = map[string]any{"status": status, "reasons": reasons}
	return Outcome{Status: status, Reasons: reasons, Verification: v, Enrichment: res, Attempts: in.Attempts}
}

// pending schedules a retry, or gives up after the spec's one hour.
func (p *Pipeline) pending(in Input, v map[string]any, reason string, timing map[string]int64, started time.Time) Outcome {
	attempts := in.Attempts + 1
	if attempts >= MaxAttempts {
		o := p.finish(in, v, StatusFailed, []string{reason}, nil, timing, started)
		o.Attempts = attempts
		return o
	}
	next := p.Now().Add(RetryEvery)
	o := p.finish(in, v, StatusPending, []string{reason}, nil, timing, started)
	o.Attempts, o.NextRetryAt = attempts, &next
	return o
}

// Deferred is the outcome for a capture whose processing failed for an unexpected reason: it
// counts as an attempt and is retried later, or fails after the spec's hour.
func (p *Pipeline) Deferred(in Input, reason string) Outcome {
	return p.pending(in, map[string]any{}, reason, map[string]int64{}, p.Now())
}

// Failed is the terminal outcome for a capture that can never be processed (for example its image
// is gone or corrupt). Without it such a capture would be retried forever and starve the others.
func (p *Pipeline) Failed(in Input, reason string) Outcome {
	o := p.finish(in, map[string]any{}, StatusFailed, []string{reason}, nil, map[string]int64{}, p.Now())
	o.Attempts = in.Attempts + 1
	return o
}
