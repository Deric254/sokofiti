package auth

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

const secret = "0123456789abcdef0123456789abcdef"

var t0 = time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)

func TestTokenRoundTripAndExpiry(t *testing.T) {
	now := t0
	tk, err := NewTokens(secret, 15*time.Minute, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := tk.Issue("user-1", "sess-1")
	c, err := tk.Verify(tok)
	if err != nil || c.Sub != "user-1" || c.Sid != "sess-1" {
		t.Fatalf("verify: %+v %v", c, err)
	}
	now = t0.Add(15*time.Minute + 20*time.Second) // inside leeway
	if _, err := tk.Verify(tok); err != nil {
		t.Fatalf("within leeway: %v", err)
	}
	now = t0.Add(16 * time.Minute)
	if _, err := tk.Verify(tok); err == nil {
		t.Fatal("expired token verified")
	}
}

func TestTokenRejectsForgeries(t *testing.T) {
	tk, _ := NewTokens(secret, time.Hour, func() time.Time { return t0 })
	other, _ := NewTokens(strings.Repeat("x", 32), time.Hour, func() time.Time { return t0 })
	good, _ := tk.Issue("u", "s")
	parts := strings.Split(good, ".")

	none := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + parts[1] + "."
	swapped := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"admin","sid":"s","iss":"sokofiti","aud":"sokofiti-api","iat":1,"exp":9999999999}`)) + "." + parts[2]
	foreign, _ := other.Issue("u", "s")
	for name, tok := range map[string]string{"alg none": none, "swapped claims": swapped, "other secret": foreign,
		"garbage": "a.b.c", "empty": "", "two parts": parts[0] + "." + parts[1]} {
		if _, err := tk.Verify(tok); err == nil {
			t.Errorf("%s: forged token accepted", name)
		}
	}
	if _, err := NewTokens("short", time.Hour, nil); err == nil {
		t.Error("short secret accepted")
	}
}
