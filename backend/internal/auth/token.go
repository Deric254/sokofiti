// Package auth provides access tokens, refresh sessions, OTP login codes and rate limiting.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	issuer   = "sokofiti"
	audience = "sokofiti-api"
	leeway   = 30 * time.Second
)

// headerB64 is the only header ever accepted, which rules out alg=none and algorithm confusion.
var headerB64 = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

var ErrInvalidToken = errors.New("invalid token")

// Claims are the access-token claims. Authorisation beyond identity is looked up per request.
type Claims struct {
	Sub string `json:"sub"` // user id
	Sid string `json:"sid"` // session id; the token dies when its session does
	Iss string `json:"iss"`
	Aud string `json:"aud"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
}

type Tokens struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

// NewTokens requires a secret of at least 32 bytes.
func NewTokens(secret string, ttl time.Duration, now func() time.Time) (*Tokens, error) {
	if len(secret) < 32 {
		return nil, errors.New("JWT_SECRET must be at least 32 characters")
	}
	return &Tokens{[]byte(secret), ttl, now}, nil
}

func (t *Tokens) TTL() time.Duration { return t.ttl }

func (t *Tokens) Issue(userID, sessionID string) (string, error) {
	now := t.now()
	body, err := json.Marshal(Claims{Sub: userID, Sid: sessionID, Iss: issuer, Aud: audience,
		Iat: now.Unix(), Exp: now.Add(t.ttl).Unix()})
	if err != nil {
		return "", err
	}
	signing := headerB64 + "." + base64.RawURLEncoding.EncodeToString(body)
	return signing + "." + t.sign(signing), nil
}

func (t *Tokens) Verify(token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != headerB64 {
		return Claims{}, ErrInvalidToken
	}
	want := t.sign(parts[0] + "." + parts[1])
	if !hmac.Equal([]byte(want), []byte(parts[2])) {
		return Claims{}, ErrInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return Claims{}, ErrInvalidToken
	}
	now := t.now()
	if c.Iss != issuer || c.Aud != audience || c.Sub == "" || c.Sid == "" ||
		now.After(time.Unix(c.Exp, 0).Add(leeway)) || now.Add(leeway).Before(time.Unix(c.Iat, 0)) {
		return Claims{}, ErrInvalidToken
	}
	return c, nil
}

func (t *Tokens) sign(s string) string {
	m := hmac.New(sha256.New, t.secret)
	m.Write([]byte(s))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
