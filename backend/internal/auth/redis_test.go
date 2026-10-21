package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

func rdb(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set")
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c := redis.NewClient(opt)
	t.Cleanup(func() { c.Close() })
	return c
}

type capture struct {
	mu   sync.Mutex
	code string
	n    int
	fail bool
}

var codeRe = regexp.MustCompile(`\b(\d{6})\b`)

func (c *capture) Send(_ context.Context, _, msg string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return errors.New("provider down")
	}
	c.code = codeRe.FindString(msg)
	c.n++
	return nil
}

func newOTP(t *testing.T) (*OTP, *capture, string) {
	t.Helper()
	cap := &capture{}
	o, err := NewOTP(rdb(t), cap, secret)
	if err != nil {
		t.Fatal(err)
	}
	return o, cap, "+2547" + fmt.Sprintf("%08d", time.Now().UnixNano()%100000000) // unique per test run
}

func TestOTPHappyPathIsSingleUse(t *testing.T) {
	o, cap, phone := newOTP(t)
	ctx := context.Background()
	if _, err := o.Request(ctx, phone, "ip-"+phone); err != nil {
		t.Fatal(err)
	}
	if err := o.Verify(ctx, phone, cap.code); err != nil {
		t.Fatalf("correct code: %v", err)
	}
	if err := o.Verify(ctx, phone, cap.code); !errors.Is(err, ErrBadCode) {
		t.Fatalf("reused code: %v", err)
	}
}

func TestOTPLocksAfterFiveWrongGuesses(t *testing.T) {
	o, cap, phone := newOTP(t)
	ctx := context.Background()
	_, _ = o.Request(ctx, phone, "ip-"+phone)
	wrong := "000000"
	if cap.code == wrong {
		wrong = "111111"
	}
	for i := 0; i < 5; i++ {
		if err := o.Verify(ctx, phone, wrong); !errors.Is(err, ErrBadCode) {
			t.Fatal(err)
		}
	}
	if err := o.Verify(ctx, phone, cap.code); !errors.Is(err, ErrBadCode) {
		t.Fatalf("correct code accepted after lockout: %v", err)
	}
}

func TestOTPConcurrentUseOfOneCodeSucceedsOnce(t *testing.T) {
	o, cap, phone := newOTP(t)
	ctx := context.Background()
	_, _ = o.Request(ctx, phone, "ip-"+phone)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if o.Verify(ctx, phone, cap.code) == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d concurrent verifications succeeded, want exactly 1", wins.Load())
	}
}

func TestOTPCooldownLimitsAndSendFailure(t *testing.T) {
	o, cap, phone := newOTP(t)
	ctx := context.Background()
	if _, err := o.Request(ctx, phone, "ip-"+phone); err != nil {
		t.Fatal(err)
	}
	if ra, err := o.Request(ctx, phone, "ip-"+phone); !errors.Is(err, ErrRateLimited) || ra <= 0 {
		t.Fatalf("immediate resend: %v retryAfter=%v", err, ra)
	}
	// provider failure must not leave a usable code behind
	_, cap2, phone2 := newOTP(t)
	phone2 += "9"
	cap2.fail = true
	o2, _ := NewOTP(o.rdb, cap2, secret)
	if _, err := o2.Request(ctx, phone2, "ip-"+phone2); err == nil {
		t.Fatal("expected send failure")
	}
	if err := o2.Verify(ctx, phone2, "123456"); !errors.Is(err, ErrBadCode) {
		t.Fatalf("code usable after failed send: %v", err)
	}
	_ = cap
}

func TestSessionRotationAndReuseDetection(t *testing.T) {
	s := NewSessions(rdb(t))
	ctx := context.Background()
	uid := event.NewUUID()
	sid, r1, err := s.Create(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.Valid(ctx, sid); !ok {
		t.Fatal("new session not valid")
	}
	gotUID, _, r2, err := s.Rotate(ctx, r1)
	if err != nil || gotUID != uid || r2 == r1 {
		t.Fatalf("rotate: %v %v", gotUID, err)
	}
	// Replaying the rotated-out token is theft: the whole session must die, including r2.
	if _, _, _, err := s.Rotate(ctx, r1); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("replay: %v", err)
	}
	if ok, _ := s.Valid(ctx, sid); ok {
		t.Fatal("session survived token reuse")
	}
	if _, _, _, err := s.Rotate(ctx, r2); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("legit token after revocation: %v", err)
	}
	for _, bad := range []string{"", "x", "a.b", sid + ".", "." + sid} {
		if _, _, _, err := s.Rotate(ctx, bad); !errors.Is(err, ErrInvalidRefresh) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSessionRevokeAndRevokeAll(t *testing.T) {
	s := NewSessions(rdb(t))
	ctx := context.Background()
	uid := event.NewUUID()
	a, _, _ := s.Create(ctx, uid)
	b, _, _ := s.Create(ctx, uid)
	_ = s.Revoke(ctx, uid, a)
	if ok, _ := s.Valid(ctx, a); ok {
		t.Fatal("revoked session valid")
	}
	if ok, _ := s.Valid(ctx, b); !ok {
		t.Fatal("other session was revoked")
	}
	_ = s.RevokeAll(ctx, uid)
	if ok, _ := s.Valid(ctx, b); ok {
		t.Fatal("RevokeAll left a session")
	}
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(rdb(t))
	ctx := context.Background()
	key := "t:" + event.NewUUID()
	for i := 0; i < 3; i++ {
		if ok, _, err := l.Allow(ctx, key, 3, time.Minute); !ok || err != nil {
			t.Fatalf("hit %d blocked: %v", i, err)
		}
	}
	if ok, ra, _ := l.Allow(ctx, key, 3, time.Minute); ok || ra <= 0 {
		t.Fatalf("4th hit allowed (ok=%v retryAfter=%v)", ok, ra)
	}
}
