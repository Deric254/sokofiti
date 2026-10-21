package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const RefreshTTL = 30 * 24 * time.Hour

var ErrInvalidRefresh = errors.New("invalid refresh token")

// Sessions stores one hash per login. The refresh secret is stored only as a SHA-256 hash.
// Each refresh rotates the secret; replaying a rotated-out secret revokes the whole session,
// which is how a stolen refresh token is detected.
type Sessions struct{ rdb *redis.Client }

func NewSessions(rdb *redis.Client) *Sessions { return &Sessions{rdb} }

func sessKey(sid string) string { return "sess:" + sid }
func userKey(uid string) string { return "usess:" + uid }
func newRandom(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
func hashSecret(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// Create starts a session and returns its id and the first refresh token.
func (s *Sessions) Create(ctx context.Context, userID string) (sid, refresh string, err error) {
	sid, secret := newRandom(16), newRandom(32)
	pipe := s.rdb.TxPipeline()
	pipe.HSet(ctx, sessKey(sid), "uid", userID, "cur", hashSecret(secret))
	pipe.Expire(ctx, sessKey(sid), RefreshTTL)
	pipe.SAdd(ctx, userKey(userID), sid)
	pipe.Expire(ctx, userKey(userID), RefreshTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return "", "", err
	}
	return sid, sid + "." + secret, nil
}

var rotate = redis.NewScript(`
local cur = redis.call('HGET', KEYS[1], 'cur')
if not cur then return {0} end
if cur == ARGV[1] then
  redis.call('HSET', KEYS[1], 'prev', cur, 'cur', ARGV[2])
  redis.call('EXPIRE', KEYS[1], ARGV[3])
  return {1, redis.call('HGET', KEYS[1], 'uid')}
end
if redis.call('HGET', KEYS[1], 'prev') == ARGV[1] then
  local uid = redis.call('HGET', KEYS[1], 'uid')
  redis.call('DEL', KEYS[1])
  redis.call('SREM', 'usess:' .. uid, string.sub(KEYS[1], 6))
  return {2}
end
return {0}`)

// Rotate validates a refresh token and returns the session's user, a new refresh token, and the session id.
func (s *Sessions) Rotate(ctx context.Context, refresh string) (userID, sid, next string, err error) {
	sid, secret, ok := strings.Cut(refresh, ".")
	if !ok || sid == "" || secret == "" || len(refresh) > 200 {
		return "", "", "", ErrInvalidRefresh
	}
	nextSecret := newRandom(32)
	res, err := rotate.Run(ctx, s.rdb, []string{sessKey(sid)}, hashSecret(secret), hashSecret(nextSecret), int(RefreshTTL.Seconds())).Slice()
	if err != nil {
		return "", "", "", err
	}
	if len(res) < 2 || res[0].(int64) != 1 {
		return "", "", "", ErrInvalidRefresh
	}
	return res[1].(string), sid, sid + "." + nextSecret, nil
}

// Valid reports whether a session is alive; access tokens are rejected once it is not.
func (s *Sessions) Valid(ctx context.Context, sid string) (bool, error) {
	n, err := s.rdb.Exists(ctx, sessKey(sid)).Result()
	return n == 1, err
}

// Revoke ends one session.
func (s *Sessions) Revoke(ctx context.Context, userID, sid string) error {
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, sessKey(sid))
	pipe.SRem(ctx, userKey(userID), sid)
	_, err := pipe.Exec(ctx)
	return err
}

// RevokeAll ends every session of a user (account deletion, "log out everywhere").
func (s *Sessions) RevokeAll(ctx context.Context, userID string) error {
	sids, err := s.rdb.SMembers(ctx, userKey(userID)).Result()
	if err != nil {
		return err
	}
	keys := []string{userKey(userID)}
	for _, sid := range sids {
		keys = append(keys, sessKey(sid))
	}
	return s.rdb.Del(ctx, keys...).Err()
}
