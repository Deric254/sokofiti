package ingest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/event"
)

var fixed = time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)

const body = `{"id":"11111111-1111-4111-8111-111111111111","type":"user.created","key_id":"dev",` +
	`"actor":{"id":"22222222-2222-4222-8222-222222222222","role":"buyer"},` +
	`"subject":{"id":"33333333-3333-4333-8333-333333333333","type":"user"},` +
	`"payload":{"phone":"+254791360805"},"timestamp":"2026-10-18T08:59:00Z","signature":"SIG"}`

func setup(t *testing.T) (http.Handler, *bus.Memory, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	kr, _ := event.ParseKeyring("dev:" + base64.StdEncoding.EncodeToString(pub))
	mem := bus.NewMemory()
	h := &Handler{Keys: kr, Pub: mem, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return fixed }}
	return h.Routes(), mem, priv
}

func signedBody(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	sig, err := event.Sign(priv, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(body, "SIG", sig, 1)
}

func do(h http.Handler, ct, b string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/events", strings.NewReader(b))
	req.Header.Set("Content-Type", ct)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestAcceptsValidEventAndKeysBySubject(t *testing.T) {
	h, mem, priv := setup(t)
	if rr := do(h, "application/json", signedBody(t, priv)); rr.Code != http.StatusAccepted {
		t.Fatalf("got %d: %s", rr.Code, rr.Body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var gotKey string
	go func() {
		_ = mem.Run(ctx, func(_ context.Context, k, _ []byte) error { gotKey = string(k); cancel(); return nil })
	}()
	<-ctx.Done()
	if gotKey != "33333333-3333-4333-8333-333333333333" {
		t.Fatalf("partition key = %q, want subject id", gotKey)
	}
}

func TestRejections(t *testing.T) {
	h, mem, priv := setup(t)
	good := signedBody(t, priv)
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)

	cases := []struct {
		name, ct, body string
		want           int
	}{
		{"wrong content type", "text/plain", good, 415},
		{"malformed json", "application/json", "{", 400},
		{"unknown type", "application/json", strings.Replace(good, "user.created", "nope", 1), 400},
		{"tampered payload", "application/json", strings.Replace(good, "254791360805", "254700000000", 1), 401},
		{"signed by other key", "application/json", strings.Replace(body, "SIG", mustSign(t, otherPriv), 1), 401},
		{"oversized", "application/json", strings.Repeat("a", 70<<10), 413},
	}
	for _, c := range cases {
		if rr := do(h, c.ct, c.body); rr.Code != c.want {
			t.Errorf("%s: got %d want %d (%s)", c.name, rr.Code, c.want, rr.Body)
		}
	}
	if n := len(mem.DeadLetters()); n != 0 {
		t.Fatal("rejected events must never reach the log")
	}

	mem.FailPublish(errors.New("broker down"))
	if rr := do(h, "application/json", good); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("publish failure: got %d want 503", rr.Code)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/readyz", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz with broker down: got %d", rr.Code)
	}
}

func mustSign(t *testing.T, k ed25519.PrivateKey) string {
	t.Helper()
	s, err := event.Sign(k, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
