package event

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)

const unsigned = `{"id":"11111111-1111-4111-8111-111111111111","type":"user.created","key_id":"dev",` +
	`"actor":{"id":"22222222-2222-4222-8222-222222222222","role":"buyer"},` +
	`"subject":{"id":"22222222-2222-4222-8222-222222222222","type":"user"},` +
	`"payload":{"phone":"+254791360805"},"timestamp":"2026-10-18T08:59:00Z","signature":"%s"}`

func signed(t *testing.T, priv ed25519.PrivateKey, body string) []byte {
	t.Helper()
	raw := []byte(strings.Replace(body, "%s", "x", 1))
	sig, err := Sign(priv, raw)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.Replace(body, "%s", sig, 1))
}

func keys(t *testing.T) (ed25519.PrivateKey, Keyring) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	kr, err := ParseKeyring("dev:" + base64.StdEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	return priv, kr
}

func TestSignVerifyRoundTrip(t *testing.T) {
	priv, kr := keys(t)
	raw := signed(t, priv, unsigned)
	e, err := Parse(raw, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.Verify(e, raw); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyIgnoresKeyOrderAndWhitespace(t *testing.T) {
	priv, kr := keys(t)
	raw := signed(t, priv, unsigned)
	e, _ := Parse(raw, now)
	reordered := strings.Replace(string(raw), `{"id"`, "{ \n \"payload\":{\"phone\":\"+254791360805\"},\"id\"", 1)
	reordered = strings.Replace(reordered, `"payload":{"phone":"+254791360805"},"timestamp"`, `"timestamp"`, 1)
	if err := kr.Verify(e, []byte(reordered)); err != nil {
		t.Fatalf("reordered envelope should verify: %v", err)
	}
}

func TestVerifyRejectsTamperingAndUnknownKeys(t *testing.T) {
	priv, kr := keys(t)
	raw := signed(t, priv, unsigned)
	e, _ := Parse(raw, now)

	tampered := []byte(strings.Replace(string(raw), "+254791360805", "+254700000000", 1))
	if err := kr.Verify(e, tampered); err == nil {
		t.Fatal("tampered payload verified")
	}
	e.KeyID = "other"
	if err := kr.Verify(e, raw); err == nil {
		t.Fatal("unknown key verified")
	}
	_, other := keys(t)
	e.KeyID = "dev"
	if err := other.Verify(e, raw); err == nil {
		t.Fatal("wrong key verified")
	}
}

func TestParseValidation(t *testing.T) {
	cases := map[string]string{
		"unknown type":  strings.Replace(unsigned, "user.created", "user.exploded", 1),
		"bad id":        strings.Replace(unsigned, "11111111-1111-4111-8111-111111111111", "nope", 1),
		"bad role":      strings.Replace(unsigned, `"role":"buyer"`, `"role":"root"`, 1),
		"future":        strings.Replace(unsigned, "08:59:00Z", "09:30:00Z", 1),
		"array payload": strings.Replace(unsigned, `{"phone":"+254791360805"}`, `[1]`, 1),
		"unknown field": strings.Replace(unsigned, `"payload"`, `"extra":1,"payload"`, 1),
		"trailing":      unsigned + `{}`,
		"bad geo":       strings.Replace(unsigned, `"payload"`, `"geo":{"lat":91,"lng":0},"payload"`, 1),
	}
	for name, body := range cases {
		if _, err := Parse([]byte(strings.Replace(body, "%s", "sig", 1)), now); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestParseKeyringRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "dev", "dev:!!!", "dev:" + base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := ParseKeyring(s); err == nil {
			t.Errorf("%q: expected error", s)
		}
	}
}
