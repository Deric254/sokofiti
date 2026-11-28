// Package capture implements the live-camera gate: single-use nonces and proof verification.
package capture

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

const NonceTTL = 5 * time.Minute

var ErrBadNonce = errors.New("nonce missing, expired, used, or not yours")

// Nonces issues single-use capture nonces bound to one user. The camera may only open after
// the server issues one, and an upload is accepted only if it consumes a live nonce.
type Nonces struct {
	rdb *redis.Client
	now func() time.Time
}

func NewNonces(rdb *redis.Client, now func() time.Time) *Nonces { return &Nonces{rdb, now} }

func nonceKey(n string) string { return "nonce:" + n }

// Issue returns a new nonce and its expiry.
func (n *Nonces) Issue(ctx context.Context, userID string) (nonce string, expires time.Time, err error) {
	nonce = event.NewUUID()
	issued := n.now()
	pipe := n.rdb.TxPipeline()
	pipe.HSet(ctx, nonceKey(nonce), "user_id", userID, "issued_at", issued.Unix())
	pipe.Expire(ctx, nonceKey(nonce), NonceTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return "", time.Time{}, err
	}
	return nonce, issued.Add(NonceTTL), nil
}

// take atomically deletes the nonce and returns {user_id, issued_at}, or false if it does not exist.
var take = redis.NewScript(`
local v = redis.call('HGETALL', KEYS[1])
if #v == 0 then return false end
redis.call('DEL', KEYS[1])
return v`)

// Consume burns a nonce. It succeeds at most once, and only for the user it was issued to.
// A nonce presented by the wrong user is also burned, so it cannot be probed.
// It returns the time the nonce was issued.
func (n *Nonces) Consume(ctx context.Context, nonce, userID string) (issuedAt time.Time, err error) {
	if len(nonce) != 36 {
		return time.Time{}, ErrBadNonce
	}
	res, err := take.Run(ctx, n.rdb, []string{nonceKey(nonce)}).Slice()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, ErrBadNonce
	}
	if err != nil {
		return time.Time{}, err
	}
	fields := map[string]string{}
	for i := 0; i+1 < len(res); i += 2 {
		fields[res[i].(string)] = res[i+1].(string)
	}
	unix, perr := strconv.ParseInt(fields["issued_at"], 10, 64)
	if perr != nil || fields["user_id"] != userID {
		return time.Time{}, ErrBadNonce
	}
	return time.Unix(unix, 0), nil
}
