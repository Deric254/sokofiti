package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/api"
	"github.com/dericbi/sokofiti/backend/internal/attest"
	"github.com/dericbi/sokofiti/backend/internal/auth"
	"github.com/dericbi/sokofiti/backend/internal/blob"
	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/capture"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/ingest"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/listing"
	"github.com/dericbi/sokofiti/backend/internal/llm"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/internal/verify"
	"github.com/dericbi/sokofiti/backend/internal/vision"
	"github.com/dericbi/sokofiti/backend/internal/vision/visiontest"
	"github.com/dericbi/sokofiti/backend/migrations"
)

const secret = "0123456789abcdef0123456789abcdef"

var codeRe = regexp.MustCompile(`\b(\d{6})\b`)

// smsBox is a fake provider that remembers the last code sent to each number.
type smsBox struct {
	mu    sync.Mutex
	codes map[string]string
}

func (b *smsBox) Send(_ context.Context, to, msg string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.codes[to] = codeRe.FindString(msg)
	return nil
}
func (b *smsBox) code(phone string) string { b.mu.Lock(); defer b.mu.Unlock(); return b.codes[phone] }

// switchVerifier is the dev attestation verifier with an outage switch.
type switchVerifier struct{ down atomic.Bool }

func (v *switchVerifier) Verify(ctx context.Context, token, binding string) (attest.Verdict, error) {
	if v.down.Load() {
		return attest.Verdict{}, errors.New("google unreachable")
	}
	return attest.Dev{}.Verify(ctx, token, binding)
}

type harness struct {
	t      *testing.T
	api    *httptest.Server
	sms    *smsBox
	st     *store.Store
	mem    *bus.Memory
	blobs  *blob.Memory
	attest *switchVerifier
	llm    *scriptedLLM
	runner *visiontest.Runner
	verify *verify.Service
	life   *lifecycle.Service
	srv    *api.Server
	skew   *atomic.Int64 // seconds added to the verifier's clock, to fast-forward retries
	events *eventTap
	seq    int
}

// eventTap fans each ingested event out to the materializer, the verifier, and a record.
type eventTap struct {
	a, b bus.Publisher
	mu   sync.Mutex
	raw  [][]byte
}

func (t *eventTap) Publish(ctx context.Context, key string, v []byte) error {
	t.mu.Lock()
	t.raw = append(t.raw, append([]byte(nil), v...))
	t.mu.Unlock()
	if err := t.a.Publish(ctx, key, v); err != nil {
		return err
	}
	return t.b.Publish(ctx, key, v)
}
func (t *eventTap) Ping(ctx context.Context) error { return t.a.Ping(ctx) }
func (t *eventTap) Close()                         {}

func (t *eventTap) ofType(typ string) [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out [][]byte
	for _, r := range t.raw {
		if strings.Contains(string(r), `"type":"`+typ+`"`) {
			out = append(out, r)
		}
	}
	return out
}

// scriptedLLM is the chain's stand-in: a fixed reply, or an outage, with a call counter.
type scriptedLLM struct {
	mu    sync.Mutex
	reply string
	down  bool
	calls int
}

func (l *scriptedLLM) Complete(context.Context, llm.Request) (llm.Response, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.down {
		return llm.Response{}, &llm.ChainError{Transient: true, Attempts: []llm.Attempt{{Provider: "x", Err: "503"}}}
	}
	return llm.Response{Text: l.reply, Provider: "groq", Model: "m", Tier: llm.Free}, nil
}

func (l *scriptedLLM) set(f func(*scriptedLLM)) { l.mu.Lock(); f(l); l.mu.Unlock() }
func (l *scriptedLLM) callCount() int           { l.mu.Lock(); defer l.mu.Unlock(); return l.calls }

const tvReply = `{"title":"Samsung 55 Inch Smart LED Television","description":"A 55 inch Samsung smart TV in working order. The screen is free of visible cracks.","category":"Electronics","subcategory":"TVs","condition":"used_good","confidence":0.92}`

func newHarness(t *testing.T) *harness {
	t.Helper()
	dbURL, redisURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if dbURL == "" || redisURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_REDIS_URL are required")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	st, err := store.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	// The gap tables survive between tests (the other tables are dropped), and LatestGaps reads the newest snapshot
	// of all areas, so a snapshot left by an earlier test could hide this test's own. Start each test empty.
	if _, err := st.DB.Exec(`DELETE FROM gap_snapshots`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`DELETE FROM gap_alerts`); err != nil {
		t.Fatal(err)
	}
	// Outbox rows left by an earlier test were signed with that test's key; start empty like the gap tables.
	if _, err := st.DB.Exec(`DELETE FROM outbox`); err != nil {
		t.Fatal(err)
	}
	opt, _ := redis.ParseURL(redisURL)
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { rdb.Close() })

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	kr, _ := event.ParseKeyring("dev:" + base64.StdEncoding.EncodeToString(pub))
	mem, vmem := bus.NewMemory(), bus.NewMemory()
	tap := &eventTap{a: mem, b: vmem}
	ing := httptest.NewServer((&ingest.Handler{Keys: kr, Pub: tap, Log: log, Now: time.Now}).Routes())
	t.Cleanup(ing.Close)
	go func() { _ = mem.Run(ctx, materialize.Handler(st, log, time.Now)) }()

	// Events now commit to the outbox with their state change; this relay is what publishes them to the log.
	relay := (&emit.Relay{Store: st, URL: ing.URL, Client: ing.Client(), Poll: 20 * time.Millisecond}).Init()
	go func() { _ = relay.Run(ctx) }()
	newEmitter := func() *emit.Emitter {
		return &emit.Emitter{Outbox: st, Key: priv, KeyID: "dev", Now: time.Now, OnCommit: relay.Wake}
	}

	box := &smsBox{codes: map[string]string{}}
	tokens, _ := auth.NewTokens(secret, 15*time.Minute, time.Now)
	otp, _ := auth.NewOTP(rdb, box, secret)
	srv := &api.Server{
		Store: st, Redis: rdb, Tokens: tokens, Sessions: auth.NewSessions(rdb), OTP: otp, Limiter: auth.NewLimiter(rdb),
		Emitter: newEmitter(),
		Log:     log, TrustIPHeader: "X-Test-IP",
	}
	blobs, att := blob.NewMemory(), &switchVerifier{}
	emitter := newEmitter()
	script := &scriptedLLM{reply: tvReply}
	runner := &visiontest.Runner{Moire: []float32{0.05}, Boxes: []visiontest.Box{{Class: "tv", Score: 0.9}}}
	skew := &atomic.Int64{}
	vnow := func() time.Time { return time.Now().Add(time.Duration(skew.Load()) * time.Second) }
	vsvc := &verify.Service{
		Pipeline: &verify.Pipeline{Blobs: blobs, Runner: runner, Enricher: script, ClassNames: vision.COCONames, Log: log, Now: vnow},
		State:    st, Emitter: emitter, Log: log, Now: vnow,
		Claim: func(context.Context, string, time.Duration) (bool, error) { return true, nil },
	}
	go func() { _ = vmem.Run(ctx, vsvc.Handle) }()
	life := &lifecycle.Service{State: st, Emitter: emitter, Log: log, Now: time.Now,
		Claim: func(context.Context, string, time.Duration) (bool, error) { return true, nil }}
	srv.Nonces, srv.Attest, srv.Blobs, srv.Now, srv.Listings = capture.NewNonces(rdb, time.Now), att, blobs, time.Now, listing.Config{}
	hs := httptest.NewServer(srv.Routes())
	t.Cleanup(hs.Close)
	return &harness{t: t, api: hs, sms: box, st: st, mem: mem, blobs: blobs, attest: att, llm: script, runner: runner, verify: vsvc, life: life, srv: srv, skew: skew, events: tap}
}

type resp struct {
	Status int
	Header http.Header
	Body   map[string]any
}

// do calls the API from a fresh fake IP so IP rate limits never couple tests together.
func (h *harness) do(method, path, token string, body any) resp {
	h.t.Helper()
	return h.doFrom("ip-"+event.NewUUID(), method, path, token, body)
}

func (h *harness) doFrom(ip, method, path, token string, body any) resp {
	h.t.Helper()
	var rd io.Reader
	if s, ok := body.(string); ok {
		rd = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.api.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-IP", ip)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	r, err := h.api.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	out := resp{Status: r.StatusCode, Header: r.Header}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

// skipCooldown clears the per-number resend cooldown and signup throttle, as waiting would.
func (h *harness) skipCooldown(phone string) {
	h.t.Helper()
	opt, _ := redis.ParseURL(os.Getenv("TEST_REDIS_URL"))
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	rdb.Del(context.Background(), "otpcd:"+phone, "rl:signup-lock:"+phone)
}

func (h *harness) newPhone() string {
	h.seq++
	return fmt.Sprintf("+2547%08d", (time.Now().UnixNano()/1000+int64(h.seq))%100000000)
}

func (h *harness) wantStatus(r resp, want int, what string) {
	h.t.Helper()
	if r.Status != want {
		h.t.Fatalf("%s: got %d want %d: %v", what, r.Status, want, r.Body)
	}
}

func dig(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

// signup runs the full OTP signup and returns phone, access and refresh tokens.
func (h *harness) signup(name string) (phone, access, refresh string) {
	h.t.Helper()
	phone = h.newPhone()
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": phone}), 202, "otp")
	r := h.do("POST", "/v1/auth/signup", "", map[string]any{"phone": phone, "code": h.sms.code(phone),
		"display_name": name, "accept_terms": true})
	h.wantStatus(r, 201, "signup")
	return phone, dig(r.Body, "tokens", "access_token").(string), dig(r.Body, "tokens", "refresh_token").(string)
}

func TestSignupLoginAndProfile(t *testing.T) {
	h := newHarness(t)
	phone, access, _ := h.signup("  Deric  ")

	me := h.do("GET", "/v1/users/me", access, nil)
	h.wantStatus(me, 200, "get me")
	if dig(me.Body, "user", "display_name") != "Deric" || dig(me.Body, "user", "phone") != phone {
		t.Fatalf("profile: %v", me.Body)
	}
	if dig(me.Body, "consents", "terms") != true {
		t.Fatalf("terms acceptance not recorded: %v", me.Body["consents"])
	}
	if dig(me.Body, "consents", "marketing") != nil {
		t.Fatal("marketing must default to no consent")
	}

	// logging in again from a second device gives an independent session
	h.skipCooldown(phone)
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": strings.TrimPrefix(phone, "+")}), 202, "otp (unnormalised)")
	l := h.do("POST", "/v1/auth/login", "", map[string]string{"phone": "0" + strings.TrimPrefix(phone, "+254"), "code": h.sms.code(phone)})
	h.wantStatus(l, 200, "login")
	h.wantStatus(h.do("GET", "/v1/auth/me", dig(l.Body, "tokens", "access_token").(string), nil), 200, "auth/me")

	patch := h.do("PATCH", "/v1/users/me", access, map[string]any{"display_name": "Deric M", "consumer_needs": []string{"tv", "fridge", "tv"}})
	h.wantStatus(patch, 200, "patch")
	if n, _ := dig(patch.Body, "user", "consumer_needs").([]any); len(n) != 2 {
		t.Fatalf("consumer_needs not deduped: %v", n)
	}
}

func TestOTPSecurity(t *testing.T) {
	h := newHarness(t)
	phone := h.newPhone()
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": phone}), 202, "otp")
	good := h.sms.code(phone)
	bad := "000000"
	if good == bad {
		bad = "111111"
	}
	body := func(code string) map[string]any {
		return map[string]any{"phone": phone, "code": code, "display_name": "X", "accept_terms": true}
	}
	h.wantStatus(h.do("POST", "/v1/auth/signup", "", body(bad)), 401, "wrong code")
	noTerms := body(good)
	noTerms["accept_terms"] = false
	h.wantStatus(h.do("POST", "/v1/auth/signup", "", noTerms), 400, "terms not accepted")
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": phone}), 429, "resend cooldown")
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": "12345"}), 400, "bad phone")

	h.wantStatus(h.do("POST", "/v1/auth/signup", "", body(good)), 201, "right code")
	r := h.do("POST", "/v1/auth/signup", "", body(good))
	h.wantStatus(r, 401, "replayed code")

	// an unknown number gets the same 202 as a known one (no account enumeration)
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": h.newPhone()}), 202, "unknown number")
	// ...and login with a valid code but no account is a clear 404 (the number is proven)
	ghost := h.newPhone()
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": ghost}), 202, "ghost otp")
	h.wantStatus(h.do("POST", "/v1/auth/login", "", map[string]string{"phone": ghost, "code": h.sms.code(ghost)}), 404, "login without account")
}

func TestDuplicateSignupIsRejected(t *testing.T) {
	h := newHarness(t)
	phone, _, _ := h.signup("First")
	h.skipCooldown(phone)
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": phone}), 202, "otp")
	r := h.do("POST", "/v1/auth/signup", "", map[string]any{"phone": phone, "code": h.sms.code(phone), "display_name": "Second", "accept_terms": true})
	h.wantStatus(r, 409, "duplicate signup")
}

func TestSessionLifecycle(t *testing.T) {
	h := newHarness(t)
	_, access, refresh := h.signup("Sess")

	rot := h.do("POST", "/v1/auth/refresh", "", map[string]string{"refresh_token": refresh})
	h.wantStatus(rot, 200, "refresh")
	newAccess, newRefresh := rot.Body["access_token"].(string), rot.Body["refresh_token"].(string)
	h.wantStatus(h.do("GET", "/v1/users/me", newAccess, nil), 200, "new access works")

	// replaying the old refresh token is treated as theft and kills the session — even the new tokens
	h.wantStatus(h.do("POST", "/v1/auth/refresh", "", map[string]string{"refresh_token": refresh}), 401, "refresh replay")
	h.wantStatus(h.do("GET", "/v1/users/me", newAccess, nil), 401, "access after theft detected")
	h.wantStatus(h.do("POST", "/v1/auth/refresh", "", map[string]string{"refresh_token": newRefresh}), 401, "refresh after revoke")
	_ = access

	_, a2, _ := h.signup("Logout")
	h.wantStatus(h.do("POST", "/v1/auth/logout", a2, nil), 204, "logout")
	h.wantStatus(h.do("GET", "/v1/users/me", a2, nil), 401, "access after logout")
}

func TestAuthRejections(t *testing.T) {
	h := newHarness(t)
	_, access, _ := h.signup("Rej")
	for name, tok := range map[string]string{"none": "", "garbage": "abc.def.ghi", "truncated": access[:len(access)-4]} {
		h.wantStatus(h.do("GET", "/v1/users/me", tok, nil), 401, name)
	}
	h.wantStatus(h.do("PATCH", "/v1/users/me", access, `{"display_name":"x","is_premium":true}`), 400, "unknown field (mass assignment)")
	h.wantStatus(h.do("PATCH", "/v1/users/me", access, `{"display_name":"x"} {"a":1}`), 400, "trailing json")
	h.wantStatus(h.do("PATCH", "/v1/users/me", access, `{`), 400, "malformed json")
	h.wantStatus(h.do("PATCH", "/v1/users/me", access, map[string]any{}), 400, "empty patch")
	h.wantStatus(h.do("PATCH", "/v1/users/me", access, map[string]any{"display_name": "bad\x00name"}), 400, "control chars")
	h.wantStatus(h.do("PATCH", "/v1/users/me", access, map[string]any{"display_name": strings.Repeat("a", 81)}), 400, "too long")
	huge := h.do("PATCH", "/v1/users/me", access, `{"display_name":"`+strings.Repeat("a", 40<<10)+`"}`)
	h.wantStatus(huge, 413, "oversized body")
	if huge.Header.Get("Cache-Control") != "no-store" || huge.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("security headers missing")
	}
}

func TestConsent(t *testing.T) {
	h := newHarness(t)
	_, access, _ := h.signup("Con")
	r := h.do("POST", "/v1/users/me/consent", access, map[string]any{"purpose": "marketing", "granted": true})
	h.wantStatus(r, 200, "grant")
	if dig(r.Body, "consents", "marketing") != true {
		t.Fatalf("not granted: %v", r.Body)
	}
	r = h.do("POST", "/v1/users/me/consent", access, map[string]any{"purpose": "marketing", "granted": false})
	if dig(r.Body, "consents", "marketing") != false {
		t.Fatalf("not revoked: %v", r.Body)
	}
	h.wantStatus(h.do("POST", "/v1/users/me/consent", access, map[string]any{"purpose": "terms", "granted": false}), 400, "cannot revoke terms")
	h.wantStatus(h.do("POST", "/v1/users/me/consent", access, map[string]any{"purpose": "nope", "granted": true}), 400, "unknown purpose")
	h.wantStatus(h.do("POST", "/v1/users/me/consent", access, map[string]any{"purpose": "analytics"}), 400, "missing granted")
}

func TestSellerLifecycle(t *testing.T) {
	h := newHarness(t)
	_, access, _ := h.signup("Shopkeeper")
	h.wantStatus(h.do("GET", "/v1/sellers/me", access, nil), 404, "no shop yet")

	shop := map[string]any{"shop_name": "Kimbo Electronics", "lat": -1.2186, "lng": 36.8856}
	r := h.do("POST", "/v1/sellers/register", access, shop)
	h.wantStatus(r, 201, "register")
	if dig(r.Body, "seller", "status") != "pending" || dig(r.Body, "seller", "radius_m") != float64(2000) {
		t.Fatalf("seller: %v", r.Body)
	}
	h.wantStatus(h.do("POST", "/v1/sellers/register", access, shop), 409, "second shop")

	p := h.do("PATCH", "/v1/sellers/me", access, map[string]any{"shop_name": "Kimbo Electronics Ltd", "radius_m": 1000})
	h.wantStatus(p, 200, "patch")
	if dig(p.Body, "seller", "radius_m") != float64(1000) || dig(p.Body, "seller", "shop_name") != "Kimbo Electronics Ltd" {
		t.Fatalf("patch: %v", p.Body)
	}
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", access, map[string]any{"radius_m": 777}), 400, "bad radius")
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", access, map[string]any{"lat": 1.0}), 400, "location is not editable")
	if me := h.do("GET", "/v1/auth/me", access, nil); dig(me.Body, "seller", "shop_name") != "Kimbo Electronics Ltd" {
		t.Fatalf("auth/me seller: %v", me.Body)
	}

	_, other, _ := h.signup("Other")
	for name, bad := range map[string]map[string]any{
		"no name":     {"shop_name": " ", "lat": -1.2, "lng": 36.8},
		"null island": {"shop_name": "S", "lat": 0, "lng": 0},
		"bad lat":     {"shop_name": "S", "lat": 91, "lng": 36.8},
		"bad radius":  {"shop_name": "S", "lat": -1.2, "lng": 36.8, "radius_m": 3},
	} {
		h.wantStatus(h.do("POST", "/v1/sellers/register", other, bad), 400, name)
	}
	// a user only ever sees their own shop
	h.wantStatus(h.do("GET", "/v1/sellers/me", other, nil), 404, "other user sees no shop")
}

func TestDeleteAccount(t *testing.T) {
	h := newHarness(t)
	phone, access, refresh := h.signup("Leaver")
	h.wantStatus(h.do("POST", "/v1/sellers/register", access, map[string]any{"shop_name": "Gone Shop", "lat": -1.2, "lng": 36.8}), 201, "register")

	h.wantStatus(h.do("DELETE", "/v1/users/me", access, nil), 204, "delete")
	h.wantStatus(h.do("GET", "/v1/users/me", access, nil), 401, "access after delete")
	h.wantStatus(h.do("POST", "/v1/auth/refresh", "", map[string]string{"refresh_token": refresh}), 401, "refresh after delete")

	var name, phoneCol *string
	_ = h.st.DB.QueryRow(`SELECT display_name, phone_e164 FROM users WHERE deleted_at IS NOT NULL AND id = (
		SELECT user_id FROM sellers WHERE shop_name = 'Gone Shop' ORDER BY created_at DESC LIMIT 1)`).Scan(&name, &phoneCol)
	if name != nil || phoneCol != nil {
		t.Fatalf("PII survived deletion: %v %v", name, phoneCol)
	}
	var status string
	_ = h.st.DB.QueryRow(`SELECT status FROM sellers WHERE shop_name = 'Gone Shop' ORDER BY created_at DESC LIMIT 1`).Scan(&status)
	if status != "suspended" {
		t.Fatalf("seller status after owner deletion = %q", status)
	}
	// the number can be used again
	h.skipCooldown(phone)
	h.wantStatus(h.do("POST", "/v1/auth/otp", "", map[string]string{"phone": phone}), 202, "otp")
	h.wantStatus(h.do("POST", "/v1/auth/signup", "", map[string]any{"phone": phone, "code": h.sms.code(phone), "display_name": "Back", "accept_terms": true}), 201, "re-signup")
}

func TestIPRateLimitAndHealth(t *testing.T) {
	h := newHarness(t)
	ip := "ip-" + event.NewUUID()
	var last resp
	for i := 0; i < 12; i++ {
		last = h.doFrom(ip, "POST", "/v1/auth/otp", "", map[string]string{"phone": "12345"})
	}
	if last.Status != 429 || last.Header.Get("Retry-After") == "" {
		t.Fatalf("otp endpoint not rate limited: %d", last.Status)
	}
	h.wantStatus(h.do("GET", "/healthz", "", nil), 200, "healthz")
	h.wantStatus(h.do("GET", "/readyz", "", nil), 200, "readyz")
}
