package attest

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBindingIsDeterministicAndInputSensitive(t *testing.T) {
	a := Binding("n1", "h1")
	if a != Binding("n1", "h1") || a == Binding("n2", "h1") || a == Binding("n1", "h2") || len(a) != 64 {
		t.Fatal("binding must be deterministic, 64 hex chars, and depend on both nonce and hash")
	}
	if got, want := bindingToNonce(a), BindingNonce("n1", "h1"); got != want {
		t.Fatalf("classic nonce form mismatch: %q vs %q", got, want)
	}
}

func TestDevVerifier(t *testing.T) {
	b := Binding("n", "h")
	if _, err := (Dev{}).Verify(context.Background(), "dev-attestation:"+b, b); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{"", "dev-attestation:", "dev-attestation:" + Binding("n", "other"), b} {
		if _, err := (Dev{}).Verify(context.Background(), tok, b); err != ErrRejected {
			t.Errorf("%q: %v", tok, err)
		}
	}
}

// fakeGoogle serves the OAuth token endpoint (verifying the RS256 assertion) and decodeIntegrityToken.
type fakeGoogle struct {
	srv        *httptest.Server
	pub        *rsa.PublicKey
	payload    map[string]any
	status     int
	oauthCalls atomic.Int32
	badAssert  atomic.Bool
}

func newFakeGoogle(t *testing.T, pub *rsa.PublicKey) *fakeGoogle {
	f := &fakeGoogle{pub: pub, status: 200}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		f.oauthCalls.Add(1)
		_ = r.ParseForm()
		parts := strings.Split(r.PostForm.Get("assertion"), ".")
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		d := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if len(parts) != 3 || rsa.VerifyPKCS1v15(f.pub, crypto.SHA256, d[:], sig) != nil {
			f.badAssert.Store(true)
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"at-1","expires_in":3600}`))
	})
	mux.HandleFunc("/v1/com.sokofiti.app:decodeIntegrityToken", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at-1" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(f.status)
		_ = json.NewEncoder(w).Encode(map[string]any{"tokenPayloadExternal": f.payload})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func goodPayload(now time.Time, binding string) map[string]any {
	return map[string]any{
		"requestDetails":  map[string]any{"requestPackageName": "com.sokofiti.app", "requestHash": binding, "timestampMillis": fmt.Sprint(now.UnixMilli())},
		"appIntegrity":    map[string]any{"appRecognitionVerdict": "PLAY_RECOGNIZED", "packageName": "com.sokofiti.app", "certificateSha256Digest": []string{"CERT"}},
		"deviceIntegrity": map[string]any{"deviceRecognitionVerdict": []string{"MEETS_BASIC_INTEGRITY", "MEETS_DEVICE_INTEGRITY"}},
	}
}

func TestPlayIntegrity(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	g := newFakeGoogle(t, &key.PublicKey)
	now := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	p := &PlayIntegrity{PackageName: "com.sokofiti.app", CertSHA256: "CERT", Endpoint: g.srv.URL, Now: func() time.Time { return now },
		Account: ServiceAccount{ClientEmail: "svc@x", PrivateKey: pemKey, TokenURI: g.srv.URL + "/token"}}
	if err := p.Init(); err != nil {
		t.Fatal(err)
	}
	ctx, token, bind := context.Background(), strings.Repeat("t", 40), Binding("n", "h")

	check := func(name string, mutate func(m map[string]any), want error) {
		t.Helper()
		g.payload, g.status = goodPayload(now, bind), 200
		if mutate != nil {
			mutate(g.payload)
		}
		_, err := p.Verify(ctx, token, bind)
		if err != want {
			t.Errorf("%s: got %v want %v", name, err, want)
		}
	}
	check("genuine app and device", nil, nil)
	check("classic nonce form", func(m map[string]any) {
		m["requestDetails"].(map[string]any)["requestHash"] = ""
		m["requestDetails"].(map[string]any)["nonce"] = BindingNonce("n", "h")
	}, nil)
	check("bound to another capture", func(m map[string]any) { m["requestDetails"].(map[string]any)["requestHash"] = Binding("n", "other") }, ErrRejected)
	check("wrong package", func(m map[string]any) { m["requestDetails"].(map[string]any)["requestPackageName"] = "evil.app" }, ErrRejected)
	check("unrecognised app", func(m map[string]any) {
		m["appIntegrity"].(map[string]any)["appRecognitionVerdict"] = "UNRECOGNIZED_VERSION"
	}, ErrRejected)
	check("wrong signing cert", func(m map[string]any) {
		m["appIntegrity"].(map[string]any)["certificateSha256Digest"] = []string{"OTHER"}
	}, ErrRejected)
	check("basic integrity only (rooted/emulator)", func(m map[string]any) {
		m["deviceIntegrity"].(map[string]any)["deviceRecognitionVerdict"] = []string{"MEETS_BASIC_INTEGRITY"}
	}, ErrRejected)
	check("no device verdict", func(m map[string]any) { m["deviceIntegrity"] = map[string]any{} }, ErrRejected)
	check("stale token", func(m map[string]any) {
		m["requestDetails"].(map[string]any)["timestampMillis"] = fmt.Sprint(now.Add(-11 * time.Minute).UnixMilli())
	}, ErrRejected)

	g.status = 400
	if _, err := p.Verify(ctx, token, bind); err != ErrRejected {
		t.Errorf("undecodable token: %v", err)
	}
	g.status = 503
	if _, err := p.Verify(ctx, token, bind); err == nil || err == ErrRejected {
		t.Errorf("google outage must be a retryable error, not a rejection: %v", err)
	}
	if _, err := p.Verify(ctx, "short", bind); err != ErrRejected {
		t.Errorf("short token: %v", err)
	}
	if g.badAssert.Load() {
		t.Error("service-account JWT assertion failed RS256 verification")
	}
	if n := g.oauthCalls.Load(); n != 1 {
		t.Errorf("oauth token fetched %d times, want 1 (cached)", n)
	}
}

// Known-answer vectors shared with the Flutter client (mobile/packages/sokofiti_capture/test).
// If either side changes the binding algorithm, both test suites fail.
func TestBindingKnownAnswers(t *testing.T) {
	const nonce = "11111111-1111-4111-8111-111111111111"
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if got, want := Binding(nonce, hash), "fcc0562339f8981e647102f5f70222b3574f1c202c4d34feb3c26225ebf400eb"; got != want {
		t.Errorf("Binding = %s", got)
	}
	if got, want := BindingNonce(nonce, hash), "_MBWIzn4mB5kcQL19wIis1dPHCAsTTT-s8JiJev0AOs"; got != want {
		t.Errorf("BindingNonce = %s", got)
	}
}
