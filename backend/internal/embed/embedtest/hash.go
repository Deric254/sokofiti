// Package embedtest provides a deterministic stand-in embedder for tests. It hashes words into a
// 384-dimension vector, so texts sharing words are similar and texts sharing none are not. It has no
// understanding of meaning: it exists to test ranking, filtering and plumbing, not search quality.
package embedtest

import (
	"context"
	"hash/fnv"
	"strings"
	"sync"
	"unicode"

	"github.com/dericbi/sokofiti/backend/internal/embed"
	"github.com/dericbi/sokofiti/backend/internal/search"
)

type Hash struct {
	mu    sync.Mutex
	Down  bool // simulate an outage
	Calls int
	last  []string
}

func (h *Hash) Model() string { return embed.Model }

func (h *Hash) Embed(_ context.Context, texts []string) ([][]float32, error) {
	h.mu.Lock()
	h.Calls++
	down := h.Down
	h.last = append([]string(nil), texts...)
	h.mu.Unlock()
	if down {
		return nil, context.DeadlineExceeded
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		// BGE models treat the retrieval instruction on queries as boilerplate; the word-hash stand-in
		// would count its words as content, so it ignores the prefix too.
		out[i] = Vector(strings.TrimPrefix(t, search.QueryInstruction))
	}
	return out, nil
}

func (h *Hash) SetDown(v bool) { h.mu.Lock(); h.Down = v; h.mu.Unlock() }

// LastTexts returns the texts of the most recent call, exactly as the caller sent them.
func (h *Hash) LastTexts() []string { h.mu.Lock(); defer h.mu.Unlock(); return h.last }
func (h *Hash) CallCount() int      { h.mu.Lock(); defer h.mu.Unlock(); return h.Calls }

// Vector is the (normalised) feature-hashed bag of words for text.
func Vector(text string) []float32 {
	v := make([]float32, embed.Dim)
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(w))
		sum := h.Sum64()
		sign := float32(1)
		if sum&1 == 1 {
			sign = -1
		}
		v[(sum>>1)%embed.Dim] += sign
	}
	if n, err := embed.Normalize(v); err == nil {
		return n
	}
	v[0] = 1 // empty or all-cancelled text: a fixed unit vector
	return v
}
