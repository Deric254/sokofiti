// Package llm is a provider-agnostic vision client with ordered failover: free providers first,
// paid providers as the fallback, each with daily request caps and a circuit breaker.
package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Tier string

const (
	Free Tier = "free"
	Paid Tier = "paid"
)

type Image struct {
	MIME string
	Data []byte
}

// Request is one stateless vision call. System should hold the large fixed prefix (taxonomy,
// rules) so providers with prompt caching can reuse it; User holds the per-item part.
type Request struct {
	System    string
	User      string
	Images    []Image
	MaxTokens int
	JSON      bool // ask the provider for JSON-only output where it supports a JSON mode
}

type Usage struct {
	PromptTokens, CompletionTokens int
	CacheHitTokens                 int // prompt tokens served from the provider's prompt cache
}

type Response struct {
	Text     string
	Provider string
	Model    string
	Tier     Tier
	Usage    Usage
	Attempts []Attempt // every provider tried before this one succeeded
}

type Attempt struct {
	Provider string
	Err      string
}

type Provider interface {
	Name() string
	Tier() Tier
	Model() string
	Complete(ctx context.Context, r Request) (Response, error)
}

type Kind int

const (
	KindTransient  Kind = iota // network error, timeout, 5xx: retry later, try next provider now
	KindRateLimit              // 429: this provider is cooling down
	KindAuth                   // 401/403: misconfigured key; this provider is unusable until fixed
	KindBadRequest             // 400/404/422 or unusable output: this provider cannot handle this request
)

// CallError is a classified provider failure.
type CallError struct {
	Kind       Kind
	Status     int
	RetryAfter time.Duration
	Msg        string
}

func (e *CallError) Error() string {
	return fmt.Sprintf("kind=%d status=%d: %s", e.Kind, e.Status, e.Msg)
}

// ChainError means no provider produced an answer. Transient is true when a later retry could
// succeed (rate limits, outages, exhausted daily caps); false when every provider rejected the
// request outright, so retrying is pointless.
type ChainError struct {
	Attempts  []Attempt
	Transient bool
}

func (e *ChainError) Error() string {
	parts := make([]string, len(e.Attempts))
	for i, a := range e.Attempts {
		parts[i] = a.Provider + ": " + a.Err
	}
	return "all llm providers failed: " + strings.Join(parts, "; ")
}

// IsTransient reports whether err is a ChainError worth retrying later.
func IsTransient(err error) bool {
	var ce *ChainError
	return errors.As(err, &ce) && ce.Transient
}
