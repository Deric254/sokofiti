package capture

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

func nonces(t *testing.T) *Nonces {
	t.Helper()
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set")
	}
	opt, _ := redis.ParseURL(url)
	c := redis.NewClient(opt)
	t.Cleanup(func() { c.Close() })
	return NewNonces(c, time.Now)
}

func TestNonceIsSingleUseAndBoundToUser(t *testing.T) {
	n, ctx := nonces(t), context.Background()
	alice, bob := event.NewUUID(), event.NewUUID()

	nonce, exp, err := n.Issue(ctx, alice)
	if err != nil || time.Until(exp) < 4*time.Minute || time.Until(exp) > 5*time.Minute+time.Second {
		t.Fatalf("issue: %v exp=%v", err, exp)
	}
	issued, err := n.Consume(ctx, nonce, alice)
	if err != nil || time.Since(issued) > 5*time.Second {
		t.Fatalf("consume: %v issued=%v", err, issued)
	}
	if _, err := n.Consume(ctx, nonce, alice); !errors.Is(err, ErrBadNonce) {
		t.Fatalf("replay: %v", err)
	}

	stolen, _, _ := n.Issue(ctx, alice)
	if _, err := n.Consume(ctx, stolen, bob); !errors.Is(err, ErrBadNonce) {
		t.Fatalf("other user's nonce accepted: %v", err)
	}
	if _, err := n.Consume(ctx, stolen, alice); !errors.Is(err, ErrBadNonce) {
		t.Fatalf("nonce survived a theft attempt: %v", err)
	}
	for _, bad := range []string{"", "x", event.NewUUID()} {
		if _, err := n.Consume(ctx, bad, alice); !errors.Is(err, ErrBadNonce) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestNonceConcurrentConsumeSucceedsOnce(t *testing.T) {
	n, ctx := nonces(t), context.Background()
	u := event.NewUUID()
	nonce, _, _ := n.Issue(ctx, u)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := n.Consume(ctx, nonce, u); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d concurrent uploads consumed one nonce, want exactly 1", wins.Load())
	}
}

func TestNonceExpires(t *testing.T) {
	n, ctx := nonces(t), context.Background()
	u := event.NewUUID()
	nonce, _, _ := n.Issue(ctx, u)
	n.rdb.PExpire(ctx, nonceKey(nonce), time.Millisecond) // fast-forward the 5-minute TTL
	time.Sleep(20 * time.Millisecond)
	if _, err := n.Consume(ctx, nonce, u); !errors.Is(err, ErrBadNonce) {
		t.Fatalf("expired nonce accepted: %v", err)
	}
}
