package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/sms"
)

const (
	OTPTTL         = 5 * time.Minute
	ResendCooldown = 30 * time.Second
	maxAttempts    = 5
	maxPerPhone    = 5  // codes per phone per 15 minutes
	maxPerIP       = 20 // codes per IP per 15 minutes
	otpWindow      = 15 * time.Minute
)

var (
	ErrRateLimited = errors.New("too many requests")
	ErrBadCode     = errors.New("invalid or expired code")
)

// OTP issues and verifies one-time login codes. Codes are 6 digits, stored only as a keyed
// hash, valid for 5 minutes, limited to 5 guesses, and consumed on first success.
type OTP struct {
	rdb    *redis.Client
	sender sms.Sender
	pepper []byte
}

func NewOTP(rdb *redis.Client, sender sms.Sender, pepper string) (*OTP, error) {
	if len(pepper) < 32 {
		return nil, errors.New("OTP_PEPPER must be at least 32 characters")
	}
	return &OTP{rdb, sender, []byte(pepper)}, nil
}

func (o *OTP) hash(phone, code string) string {
	m := hmac.New(sha256.New, o.pepper)
	m.Write([]byte(phone + ":" + code))
	return hex.EncodeToString(m.Sum(nil))
}

// Request sends a code. It behaves identically for known and unknown numbers.
// RetryAfter is set when the error is ErrRateLimited.
func (o *OTP) Request(ctx context.Context, phone, ip string) (retryAfter time.Duration, err error) {
	if ok, err := o.rdb.SetNX(ctx, "otpcd:"+phone, 1, ResendCooldown).Result(); err != nil {
		return 0, err
	} else if !ok {
		ttl, _ := o.rdb.TTL(ctx, "otpcd:"+phone).Result()
		return max(ttl, time.Second), ErrRateLimited
	}
	for _, lim := range []struct {
		key string
		max int64
	}{{"otprl:p:" + phone, maxPerPhone}, {"otprl:i:" + ip, maxPerIP}} {
		n, err := incrWindow(ctx, o.rdb, lim.key, otpWindow)
		if err != nil {
			return 0, err
		}
		if n > lim.max {
			ttl, _ := o.rdb.TTL(ctx, lim.key).Result()
			return max(ttl, time.Second), ErrRateLimited
		}
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return 0, err
	}
	code := fmt.Sprintf("%06d", n.Int64())
	key := "otp:" + phone
	pipe := o.rdb.TxPipeline()
	pipe.Del(ctx, key)
	pipe.HSet(ctx, key, "h", o.hash(phone, code), "n", 0)
	pipe.Expire(ctx, key, OTPTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	if err := o.sender.Send(ctx, phone, fmt.Sprintf("Your SokoFiti code is %s. It expires in 5 minutes.", code)); err != nil {
		o.rdb.Del(ctx, key)
		return 0, fmt.Errorf("send otp: %w", err)
	}
	return 0, nil
}

// take atomically counts a guess and returns the stored hash, or nil once guesses are exhausted.
var take = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then return false end
local n = redis.call('HINCRBY', KEYS[1], 'n', 1)
if n > tonumber(ARGV[1]) then redis.call('DEL', KEYS[1]); return false end
return redis.call('HGET', KEYS[1], 'h')`)

// Verify consumes the code on success. Wrong guesses count against a limit of 5 per code.
func (o *OTP) Verify(ctx context.Context, phone, code string) error {
	if len(code) != 6 {
		return ErrBadCode
	}
	stored, err := take.Run(ctx, o.rdb, []string{"otp:" + phone}, maxAttempts).Result()
	if errors.Is(err, redis.Nil) {
		return ErrBadCode
	}
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(stored.(string)), []byte(o.hash(phone, code))) {
		return ErrBadCode
	}
	// DEL returning 1 means this request won; a concurrent request with the same code gets 0.
	if n, err := o.rdb.Del(ctx, "otp:"+phone).Result(); err != nil {
		return err
	} else if n != 1 {
		return ErrBadCode
	}
	return nil
}
