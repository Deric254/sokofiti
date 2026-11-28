package llm

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Caps limits requests per provider per UTC day. This protects free quotas from being burned
// by retries and bounds paid spend. Reserve returns false when the cap is reached.
type Caps interface {
	Reserve(ctx context.Context, provider string) (bool, error)
	Refund(ctx context.Context, provider string)
}

const (
	breakerFailures = 3
	breakerOpen     = 30 * time.Second
	authCooldown    = 10 * time.Minute
	defaultCooldown = 60 * time.Second
	maxCooldown     = 15 * time.Minute
)

type state struct {
	fails     int
	openUntil time.Time
}

// Chain tries providers in order. Put free providers first and paid ones last: the first
// provider that is available, within its cap, and answers wins.
type Chain struct {
	providers []Provider
	caps      Caps
	log       *slog.Logger
	now       func() time.Time

	mu    sync.Mutex
	state map[string]*state
}

func NewChain(providers []Provider, caps Caps, log *slog.Logger, now func() time.Time) (*Chain, error) {
	if len(providers) == 0 {
		return nil, errNoProviders
	}
	return &Chain{providers: providers, caps: caps, log: log, now: now, state: map[string]*state{}}, nil
}

// Providers returns the configured providers in priority order.
func (c *Chain) Providers() []Provider { return c.providers }

func (c *Chain) open(name string) (until time.Time, isOpen bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.state[name]
	if s == nil || !c.now().Before(s.openUntil) {
		return time.Time{}, false
	}
	return s.openUntil, true
}

func (c *Chain) update(name string, fn func(*state)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.state[name]
	if s == nil {
		s = &state{}
		c.state[name] = s
	}
	fn(s)
}

func (c *Chain) Complete(ctx context.Context, r Request) (Response, error) {
	var attempts []Attempt
	transient := false
	for _, p := range c.providers {
		if err := ctx.Err(); err != nil {
			return Response{}, err
		}
		name := p.Name()
		if until, isOpen := c.open(name); isOpen {
			attempts = append(attempts, Attempt{name, "unavailable until " + until.UTC().Format(time.RFC3339)})
			transient = true
			continue
		}
		ok, err := c.caps.Reserve(ctx, name)
		if err != nil {
			c.log.Error("llm cap check failed; skipping provider", "provider", name, "err", err)
			attempts = append(attempts, Attempt{name, "cap check failed"})
			transient = true
			continue
		}
		if !ok {
			attempts = append(attempts, Attempt{name, "daily cap reached"})
			transient = true
			continue
		}
		resp, err := p.Complete(ctx, r)
		if err == nil {
			c.update(name, func(s *state) { s.fails, s.openUntil = 0, time.Time{} })
			resp.Attempts = attempts
			return resp, nil
		}
		if ctx.Err() != nil {
			c.caps.Refund(ctx, name)
			return Response{}, ctx.Err()
		}
		ce, isCall := err.(*CallError)
		if !isCall {
			ce = &CallError{Kind: KindTransient, Msg: err.Error()}
		}
		attempts = append(attempts, Attempt{name, ce.Error()})
		c.log.Warn("llm provider failed", "provider", name, "model", p.Model(), "kind", ce.Kind, "status", ce.Status)
		switch ce.Kind {
		case KindRateLimit:
			c.coolDown(name, ce.RetryAfter)
			transient = true
		case KindAuth:
			c.log.Error("llm provider rejected our credentials; disabling for 10 minutes", "provider", name)
			c.update(name, func(s *state) { s.openUntil = c.now().Add(authCooldown) })
		case KindTransient:
			c.caps.Refund(ctx, name) // a failed call should not eat quota
			c.update(name, func(s *state) {
				if s.fails++; s.fails >= breakerFailures {
					s.openUntil = c.now().Add(breakerOpen)
				}
			})
			transient = true
		}
	}
	return Response{}, &ChainError{Attempts: attempts, Transient: transient}
}

func (c *Chain) coolDown(name string, d time.Duration) {
	if d <= 0 {
		d = defaultCooldown
	}
	d = min(d, maxCooldown)
	c.update(name, func(s *state) { s.openUntil = c.now().Add(d) })
}

// --- caps implementations ---------------------------------------------------------------------

// RedisCaps counts requests per provider per UTC day across all replicas. A limit of 0 (or a
// provider with no entry) means unlimited.
type RedisCaps struct {
	RDB    *redis.Client
	Limits map[string]int
	Now    func() time.Time
}

var reserve = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('EXPIRE', KEYS[1], 172800) end
if n > tonumber(ARGV[1]) then redis.call('DECR', KEYS[1]); return 0 end
return 1`)

func (r *RedisCaps) key(provider string) string {
	return fmt.Sprintf("llm:cap:%s:%s", provider, r.Now().UTC().Format("20060102"))
}

func (r *RedisCaps) Reserve(ctx context.Context, provider string) (bool, error) {
	limit := r.Limits[provider]
	if limit <= 0 {
		return true, nil
	}
	n, err := reserve.Run(ctx, r.RDB, []string{r.key(provider)}, limit).Int()
	return n == 1, err
}

func (r *RedisCaps) Refund(ctx context.Context, provider string) {
	if r.Limits[provider] > 0 {
		r.RDB.Decr(ctx, r.key(provider))
	}
}

// MemoryCaps is a per-process Caps for tests and single-replica development.
type MemoryCaps struct {
	mu     sync.Mutex
	Limits map[string]int
	used   map[string]int
}

func (m *MemoryCaps) Reserve(_ context.Context, p string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.used == nil {
		m.used = map[string]int{}
	}
	if l := m.Limits[p]; l > 0 && m.used[p] >= l {
		return false, nil
	}
	m.used[p]++
	return true, nil
}

func (m *MemoryCaps) Refund(_ context.Context, p string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.used[p] > 0 {
		m.used[p]--
	}
}

func (m *MemoryCaps) Used(p string) int { m.mu.Lock(); defer m.mu.Unlock(); return m.used[p] }
