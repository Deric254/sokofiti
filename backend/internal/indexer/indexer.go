// Package indexer keeps listing embeddings current. A vector is derived data: it is computed from a
// listing's title and description, stamped with the model and an md5 of that text, and recomputed
// whenever either changes. Nothing here is a source of truth, so the whole index can be rebuilt.
package indexer

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/embed"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

const (
	defaultBatch     = 32
	maxBatchesPerRun = 20 // bounds one pass so a large backlog cannot starve the next tick
)

// State is the part of the store the indexer needs.
type State interface {
	EmbeddingsDue(ctx context.Context, model string, limit int) ([]store.EmbedJob, error)
	SetEmbedding(ctx context.Context, id, vector, model, md5hex string) (bool, error)
}

type Service struct {
	State    State
	Embedder embed.Embedder
	Log      *slog.Logger
	Batch    int // listings per provider call; defaults to 32
}

// Text is what gets embedded for a listing (spec G3).
func Text(title, description string) string { return title + " " + description }

func sum(text string) string { h := md5.Sum([]byte(text)); return hex.EncodeToString(h[:]) }

// RunOnce embeds listings that are missing a current vector and returns how many it stored. It stops
// at the first outage (the provider chain already rate-limits retries). A listing the provider
// rejects is skipped for the rest of the pass, so it can neither block the others nor be reported
// as an outage; it is retried on the next pass.
func (s *Service) RunOnce(ctx context.Context) (int, error) {
	batch := s.Batch
	if batch <= 0 || batch > 64 {
		batch = defaultBatch
	}
	model, stored := s.Embedder.Model(), 0
	rejected := map[string]bool{}
	for i := 0; i < maxBatchesPerRun; i++ {
		due, err := s.State.EmbeddingsDue(ctx, model, batch+len(rejected))
		if err != nil {
			return stored, err
		}
		jobs := due[:0:0]
		for _, j := range due {
			if !rejected[j.ID] && len(jobs) < batch {
				jobs = append(jobs, j)
			}
		}
		if len(jobs) == 0 {
			return stored, nil
		}
		n, bad, err := s.embedBatch(ctx, model, jobs)
		stored += n
		for _, id := range bad {
			rejected[id] = true
		}
		switch {
		case err != nil && len(jobs) == 1 && stored > 0 && ctx.Err() == nil:
			// the provider answered other listings this pass, so this one is the problem, not an outage
			s.Log.Warn("listing could not be embedded", "listing", jobs[0].ID, "err", err)
			rejected[jobs[0].ID] = true
		case err != nil:
			return stored, err
		case n == 0 && len(bad) == 0:
			return stored, nil // all stale: do not spin on the same rows
		}
	}
	return stored, nil
}

// embedBatch embeds jobs in one call, falling back to one call per listing if the batch fails. It
// returns how many vectors were stored and the ids the provider rejected.
func (s *Service) embedBatch(ctx context.Context, model string, jobs []store.EmbedJob) (int, []string, error) {
	texts := make([]string, len(jobs))
	for i, j := range jobs {
		texts[i] = j.Text
	}
	vecs, err := s.Embedder.Embed(ctx, texts)
	if err == nil {
		n, serr := s.store(ctx, model, jobs, vecs)
		return n, nil, serr
	}
	if ctx.Err() != nil || len(jobs) == 1 {
		return 0, nil, err
	}
	stored, rejected := 0, []string(nil)
	for _, j := range jobs {
		v, err := s.Embedder.Embed(ctx, []string{j.Text})
		if err != nil {
			if ctx.Err() != nil {
				return stored, rejected, ctx.Err()
			}
			s.Log.Warn("listing could not be embedded", "listing", j.ID, "err", err)
			rejected = append(rejected, j.ID)
			continue
		}
		n, serr := s.store(ctx, model, []store.EmbedJob{j}, v)
		stored += n
		if serr != nil {
			return stored, rejected, serr
		}
	}
	if len(rejected) == len(jobs) {
		return 0, nil, err // every item failed: that is an outage, not bad listings
	}
	return stored, rejected, nil
}

func (s *Service) store(ctx context.Context, model string, jobs []store.EmbedJob, vecs [][]float32) (int, error) {
	if len(vecs) != len(jobs) {
		return 0, errors.New("embedder returned the wrong number of vectors")
	}
	stored := 0
	for i, j := range jobs {
		ok, err := s.State.SetEmbedding(ctx, j.ID, embed.VectorLiteral(vecs[i]), model, sum(j.Text))
		if err != nil {
			return stored, err
		}
		if ok {
			stored++
		}
	}
	return stored, nil
}

// Run indexes immediately and then every interval until ctx ends.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		switch n, err := s.RunOnce(ctx); {
		case ctx.Err() != nil:
			return
		case err != nil:
			s.Log.Warn("embedding pass failed; will retry", "stored", n, "err", err)
		case n > 0:
			s.Log.Info("listings embedded", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
