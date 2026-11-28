package auth

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

var incr = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return n`)

// incrWindow counts hits in a fixed window; the window starts at the first hit.
func incrWindow(ctx context.Context, rdb *redis.Client, key string, window time.Duration) (int64, error) {
	return incr.Run(ctx, rdb, []string{key}, window.Milliseconds()).Int64()
}

// Limiter is a fixed-window rate limiter keyed by an arbitrary string.
type Limiter struct{ rdb *redis.Client }

func NewLimiter(rdb *redis.Client) *Limiter { return &Limiter{rdb} }

// Allow records a hit and reports whether it is within limit per window.
func (l *Limiter) Allow(ctx context.Context, key string, limit int64, window time.Duration) (ok bool, retryAfter time.Duration, err error) {
	n, err := incrWindow(ctx, l.rdb, "rl:"+key, window)
	if err != nil {
		return false, 0, err
	}
	if n <= limit {
		return true, 0, nil
	}
	ttl, _ := l.rdb.TTL(ctx, "rl:"+key).Result()
	return false, max(ttl, time.Second), nil
}
