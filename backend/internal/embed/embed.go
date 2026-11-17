// Package embed turns text into 384-dimension unit vectors for semantic search. Providers differ in
// who hosts the model, never in which model: vectors from different models are not comparable, so a
// chain refuses to mix them.
package embed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	Dim = 384
	// Model is the one model this index uses (spec 3.4: BGE-small-en). Stored with every vector.
	Model = "BAAI/bge-small-en-v1.5"

	maxBatch    = 64
	maxTextRune = 2000
	cooldown    = 30 * time.Second
)

type Embedder interface {
	// Embed returns one unit vector per text, in order.
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	// Model names the model that produced the vectors.
	Model() string
}

// Normalize scales v to unit length. It rejects wrong sizes and non-finite or all-zero vectors,
// which would silently corrupt every similarity computed against them.
func Normalize(v []float32) ([]float32, error) {
	if len(v) != Dim {
		return nil, fmt.Errorf("embedding has %d dimensions, want %d", len(v), Dim)
	}
	var sum float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil, errors.New("embedding contains a non-finite value")
		}
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return nil, errors.New("embedding is all zeros")
	}
	norm := float32(math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x / norm
	}
	return out, nil
}

// VectorLiteral renders v in pgvector's text form, "[0.1,0.2,...]".
func VectorLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// finish validates a provider's raw output against the request and normalises it.
func finish(raw [][]float32, want int) ([][]float32, error) {
	if len(raw) != want {
		return nil, fmt.Errorf("provider returned %d embeddings for %d texts", len(raw), want)
	}
	out := make([][]float32, want)
	for i, v := range raw {
		n, err := Normalize(v)
		if err != nil {
			return nil, fmt.Errorf("embedding %d: %w", i, err)
		}
		out[i] = n
	}
	return out, nil
}

func clean(texts []string) ([]string, error) {
	if len(texts) == 0 || len(texts) > maxBatch {
		return nil, fmt.Errorf("embed between 1 and %d texts per call", maxBatch)
	}
	out := make([]string, len(texts))
	for i, t := range texts {
		t = strings.TrimSpace(t)
		if t == "" {
			return nil, errors.New("cannot embed empty text")
		}
		if r := []rune(t); len(r) > maxTextRune {
			t = string(r[:maxTextRune])
		}
		out[i] = t
	}
	return out, nil
}

// Chain tries providers in order, skipping one that recently failed. All providers must serve the
// same model.
type Chain struct {
	providers []Embedder
	log       *slog.Logger
	now       func() time.Time

	mu   sync.Mutex
	cool map[int]time.Time
}

func NewChain(log *slog.Logger, now func() time.Time, providers ...Embedder) (*Chain, error) {
	if len(providers) == 0 {
		return nil, errors.New("no embedding providers configured")
	}
	for _, p := range providers[1:] {
		if p.Model() != providers[0].Model() {
			return nil, fmt.Errorf("embedding providers serve different models (%s vs %s): their vectors cannot be compared", providers[0].Model(), p.Model())
		}
	}
	return &Chain{providers: providers, log: log, now: now, cool: map[int]time.Time{}}, nil
}

func (c *Chain) Model() string { return c.providers[0].Model() }

func (c *Chain) cooling(i int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now().Before(c.cool[i])
}

func (c *Chain) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	texts, err := clean(texts)
	if err != nil {
		return nil, err
	}
	var errs []error
	for i, p := range c.providers {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if c.cooling(i) {
			errs = append(errs, fmt.Errorf("provider %d cooling down", i+1))
			continue
		}
		vecs, err := p.Embed(ctx, texts)
		if err == nil {
			if vecs, err = finish(vecs, len(texts)); err == nil {
				return vecs, nil
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.log.Warn("embedding provider failed", "provider", i+1, "err", err)
		c.mu.Lock()
		c.cool[i] = c.now().Add(cooldown)
		c.mu.Unlock()
		errs = append(errs, err)
	}
	return nil, fmt.Errorf("all embedding providers failed: %w", errors.Join(errs...))
}
