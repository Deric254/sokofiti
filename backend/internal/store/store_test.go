package store_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/ingest"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/migrations"
)

const (
	userID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	sellerID  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	listingID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	token     = "test-token"
)

type env struct {
	st    *store.Store
	mem   *bus.Memory
	ing   http.Handler
	api   http.Handler
	priv  ed25519.PrivateKey
	n     int
	mu    sync.Mutex
	clock time.Time
}

func (e *env) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.clock.Add(time.Hour)
}

func (e *env) tick() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.clock = e.clock.Add(time.Second)
	return e.clock
}

func newEnv(t *testing.T) *env {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.DB.Exec(`DROP TABLE IF EXISTS events_applied, users, sellers, listings, consents, consent_log, captures, swipes, deck_audit, search_log CASCADE`); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx, migrations.FS); err != nil { // idempotent
		t.Fatalf("second migrate: %v", err)
	}

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	kr, _ := event.ParseKeyring("dev:" + base64.StdEncoding.EncodeToString(pub))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := &env{st: st, mem: bus.NewMemory(), priv: priv, clock: time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)}
	now := e.now
	e.ing = (&ingest.Handler{Keys: kr, Pub: e.mem, Log: log, Now: now}).Routes()
	e.api = (&materialize.API{Store: st, Token: token, Ready: st.DB.PingContext}).Routes()

	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = e.mem.Run(ctx, materialize.Handler(st, log, now)) }()
	return e
}

// emit signs and posts one event through the real ingest handler, timestamped now.
func (e *env) emit(t *testing.T, id, typ, subject, payload string) {
	t.Helper()
	e.emitAt(t, id, typ, subject, payload, e.tick())
}

// emitAt is emit with an explicit event timestamp, to model events arriving out of order.
func (e *env) emitAt(t *testing.T, id, typ, subject, payload string, ts time.Time) {
	t.Helper()
	e.n++
	if id == "" {
		id = fmt.Sprintf("00000000-0000-4000-8000-%012d", e.n)
	}
	raw := fmt.Sprintf(`{"id":%q,"type":%q,"key_id":"dev","actor":{"id":%q,"role":"system"},`+
		`"subject":{"id":%q,"type":"x"},"payload":%s,"timestamp":%q,"signature":"S"}`,
		id, typ, userID, subject, payload, ts.Format(time.RFC3339))
	sig, err := event.Sign(e.priv, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/events", strings.NewReader(strings.Replace(raw, `"S"`, `"`+sig+`"`, 1)))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	e.ing.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("emit %s: %d %s", typ, rr.Code, rr.Body)
	}
}

// state polls the read API until the row appears and field matches want.
func (e *env) state(t *testing.T, table, id, field string, want any) map[string]any {
	t.Helper()
	var row map[string]any
	for i := 0; i < 200; i++ {
		req := httptest.NewRequest("GET", "/v1/state/"+table+"/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		e.api.ServeHTTP(rr, req)
		if rr.Code == 200 {
			row = map[string]any{}
			_ = json.Unmarshal(rr.Body.Bytes(), &row)
			if norm(row[field]) == norm(want) {
				return row
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s/%s: %s never became %v (last row: %v)", table, id, field, want, row)
	return nil
}

func TestEndToEndLifecycle(t *testing.T) {
	e := newEnv(t)
	e.emit(t, "", "user.created", userID, `{"phone":"+254791360805","display_name":" Deric "}`)
	u := e.state(t, "users", userID, "display_name", "Deric")
	if u["phone_e164"] != "+254791360805" {
		t.Fatalf("phone: %v", u["phone_e164"])
	}

	e.emit(t, "", "seller.created", sellerID, fmt.Sprintf(`{"user_id":%q,"shop_name":"Kimbo Electronics","lat":-1.2186,"lng":36.8856}`, userID))
	e.emit(t, "", "seller.verified", sellerID, `{}`)
	s := e.state(t, "sellers", sellerID, "status", "verified")
	if s["radius_m"].(float64) != 2000 {
		t.Fatalf("default radius: %v", s["radius_m"])
	}

	e.emit(t, "", "listing.created", listingID, fmt.Sprintf(
		`{"seller_id":%q,"title":"Samsung 55 inch TV","category":"Electronics","condition":"used_good","base_price_cents":3500000,"lat":-1.2186,"lng":36.8856,"proof_chain":{"verification":{"moire_score":0.04}}}`, sellerID))
	l := e.state(t, "listings", listingID, "display_price_cents", 3850000)
	if l["status"] != "draft" {
		t.Fatalf("new listing status: %v", l["status"])
	}

	e.emit(t, "", "listing.sold", listingID, `{}`) // illegal from draft: must be ignored
	e.emit(t, "", "listing.published", listingID, `{}`)
	l = e.state(t, "listings", listingID, "status", "published")
	if l["published_at"] == nil {
		t.Fatal("published_at not set")
	}

	e.emit(t, "", "listing.updated", listingID, `{"base_price_cents":3450000}`)
	e.state(t, "listings", listingID, "display_price_cents", 3795000) // 34,500 + 10%

	e.emit(t, "", "listing.sold", listingID, `{}`)
	e.state(t, "listings", listingID, "status", "sold")

	e.emit(t, "", "user.deleted", userID, `{}`)
}

func TestDeletedUserIsAnonymised(t *testing.T) {
	e := newEnv(t)
	e.emit(t, "", "user.created", userID, `{"phone":"+254791360805","display_name":"Deric"}`)
	e.state(t, "users", userID, "display_name", "Deric")
	e.emit(t, "", "user.deleted", userID, `{}`)
	for i := 0; i < 200; i++ {
		var phone, name *string
		_ = e.st.DB.QueryRow(`SELECT phone_e164, display_name FROM users WHERE id = $1`, userID).Scan(&phone, &name)
		if phone == nil && name == nil {
			e.emit(t, "", "user.updated", userID, `{"display_name":"Zombie"}`) // must not resurrect PII
			time.Sleep(100 * time.Millisecond)
			_ = e.st.DB.QueryRow(`SELECT display_name FROM users WHERE id = $1`, userID).Scan(&name)
			if name != nil {
				t.Fatal("update after delete resurrected PII")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("user was not anonymised")
}

func TestReplayIsIdempotentAndPoisonGoesToDLQ(t *testing.T) {
	e := newEnv(t)
	const dup = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	// The same event delivered three times (at-least-once delivery) must apply once.
	for i := 0; i < 3; i++ {
		e.emit(t, dup, "user.created", userID, `{"phone":"+254791360805"}`)
	}
	e.state(t, "users", userID, "phone_e164", "+254791360805")
	e.emit(t, "", "user.updated", userID, `{"display_name":"A"}`)
	e.state(t, "users", userID, "display_name", "A")
	// Re-deliver the original create: must not overwrite later state or double-count.
	e.emit(t, dup, "user.created", userID, `{"phone":"+254791360805"}`)
	time.Sleep(100 * time.Millisecond)
	var applied int
	_ = e.st.DB.QueryRow(`SELECT count(*) FROM events_applied WHERE event_id = $1`, dup).Scan(&applied)
	if applied != 1 {
		t.Fatalf("event applied %d times", applied)
	}
	e.state(t, "users", userID, "display_name", "A")

	// A signed-but-malformed payload is parked, and does not block the stream behind it.
	e.emit(t, "", "user.created", sellerID, `{"phone":"not-a-phone"}`)
	e.emit(t, "", "user.created", listingID, `{"phone":"+254700000001"}`)
	e.state(t, "users", listingID, "phone_e164", "+254700000001")
	if n := len(e.mem.DeadLetters()); n != 1 {
		t.Fatalf("dead letters = %d, want 1", n)
	}
}

func TestReadAPIAuthAndValidation(t *testing.T) {
	e := newEnv(t)
	get := func(path, auth string) int {
		req := httptest.NewRequest("GET", path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rr := httptest.NewRecorder()
		e.api.ServeHTTP(rr, req)
		return rr.Code
	}
	if c := get("/v1/state/users/"+userID, ""); c != 401 {
		t.Errorf("no token: %d", c)
	}
	if c := get("/v1/state/users/"+userID, "Bearer wrong"); c != 401 {
		t.Errorf("wrong token: %d", c)
	}
	if c := get("/v1/state/users/not-a-uuid", "Bearer "+token); c != 400 {
		t.Errorf("bad id: %d", c)
	}
	if c := get("/v1/state/users/"+userID, "Bearer "+token); c != 404 {
		t.Errorf("missing row: %d", c)
	}
	if c := get("/readyz", ""); c != 200 {
		t.Errorf("readyz: %d", c)
	}
}

// norm renders JSON numbers without exponent notation so 3.85e+06 equals 3850000.
func norm(v any) string {
	if f, ok := v.(float64); ok {
		return fmt.Sprintf("%.0f", f)
	}
	if i, ok := v.(int); ok {
		return fmt.Sprint(i)
	}
	return fmt.Sprint(v)
}

func TestRacingSignupsForOnePhoneParkTheLoserWithoutBlocking(t *testing.T) {
	e := newEnv(t)
	other := "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	e.emit(t, "", "user.created", userID, `{"phone":"+254791360805"}`)
	e.state(t, "users", userID, "phone_e164", "+254791360805")
	e.emit(t, "", "user.created", other, `{"phone":"+254791360805"}`) // unique violation: must not retry forever
	e.emit(t, "", "user.created", sellerID, `{"phone":"+254700000002"}`)
	e.state(t, "users", sellerID, "phone_e164", "+254700000002")
	if n := len(e.mem.DeadLetters()); n != 1 {
		t.Fatalf("dead letters = %d, want 1", n)
	}
}

func TestConsentAndSellerUpdate(t *testing.T) {
	e := newEnv(t)
	e.emit(t, "", "user.created", userID, `{"phone":"+254791360805"}`)
	e.emit(t, "", "consent.granted", userID, `{"purpose":"terms","version":"2026-10"}`)
	e.emit(t, "", "consent.granted", userID, `{"purpose":"marketing"}`)
	e.emit(t, "", "consent.revoked", userID, `{"purpose":"marketing"}`)
	e.emit(t, "", "consent.revoked", userID, `{"purpose":"terms"}`) // illegal: parked
	e.emit(t, "", "seller.created", sellerID, fmt.Sprintf(`{"user_id":%q,"shop_name":"Shop","lat":-1.2,"lng":36.8}`, userID))
	e.emit(t, "", "seller.updated", sellerID, `{"shop_name":"  New Name ","radius_m":1000}`)
	e.state(t, "sellers", sellerID, "radius_m", 1000)

	c, err := e.st.Consents(context.Background(), userID)
	if err != nil || !c["terms"] || c["marketing"] {
		t.Fatalf("consents = %v, %v", c, err)
	}
	var logRows int
	_ = e.st.DB.QueryRow(`SELECT count(*) FROM consent_log WHERE user_id = $1`, userID).Scan(&logRows)
	if logRows != 3 {
		t.Fatalf("consent_log rows = %d, want 3 (append-only history)", logRows)
	}
	sel, _ := e.st.SellerByUser(context.Background(), userID)
	if sel.ShopName != "New Name" {
		t.Fatalf("shop_name = %q", sel.ShopName)
	}
	if n := len(e.mem.DeadLetters()); n != 1 {
		t.Fatalf("dead letters = %d, want 1 (terms revoke)", n)
	}
}

const captureID = "ffffffff-ffff-4fff-8fff-ffffffffffff"

func acceptedPayload(sellerID string) string {
	return fmt.Sprintf(`{"seller_id":%q,"image_key":"captures/%s/%s.jpg","content_type":"image/jpeg","bytes":1000,"width":800,"height":600,`+
		`"sensor_hash":%q,"nonce":"abababab-abab-4bab-8bab-abababababab","exif_at":"2026-10-18T09:00:00Z","lat":-1.2,"lng":36.8,"accuracy_m":9,"proof":{}}`,
		sellerID, sellerID, captureID, strings.Repeat("a", 64))
}

func (e *env) captureState(t *testing.T, wantStatus string) (status string, attempts int) {
	t.Helper()
	for i := 0; i < 200; i++ {
		_ = e.st.DB.QueryRow(`SELECT status, attempts FROM captures WHERE id = $1`, captureID).Scan(&status, &attempts)
		if status == wantStatus {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("capture status %q never became %q", status, wantStatus)
	return
}

func TestCaptureVerdictLifecycle(t *testing.T) {
	e := newEnv(t)
	e.emit(t, "", "capture.accepted", captureID, acceptedPayload(sellerID))
	e.captureState(t, "accepted")

	soon := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	e.emit(t, "", "capture.verified", captureID, fmt.Sprintf(`{"status":"pending_enrichment","reasons":["llm_unavailable"],"verification":{"moire":{}},"attempts":1,"next_retry_at":%q}`, soon))
	if _, n := e.captureState(t, "pending_enrichment"); n != 1 {
		t.Fatalf("attempts = %d", n)
	}
	due, _ := e.st.DuePending(context.Background(), time.Now().Add(10*time.Minute), 10)
	notYet, _ := e.st.DuePending(context.Background(), time.Now(), 10)
	if len(due) != 1 || due[0].ID != captureID || due[0].Attempts != 1 || len(notYet) != 0 {
		t.Fatalf("retry schedule: due=%v notYet=%v", due, notYet)
	}

	e.emit(t, "", "capture.verified", captureID, `{"status":"verified","reasons":[],"verification":{"decision":{}},"enrichment":{"category":"Electronics"},"attempts":1}`)
	e.captureState(t, "verified")
	var enrichment, reasons string
	var next *time.Time
	_ = e.st.DB.QueryRow(`SELECT enrichment::TEXT, reasons::TEXT, next_retry_at FROM captures WHERE id = $1`, captureID).Scan(&enrichment, &reasons, &next)
	if !strings.Contains(enrichment, "Electronics") || reasons != "[]" || next != nil {
		t.Fatalf("enrichment=%s reasons=%s next=%v", enrichment, reasons, next)
	}
	if left, _ := e.st.DuePending(context.Background(), time.Now().Add(time.Hour), 10); len(left) != 0 {
		t.Fatal("a verified capture is still scheduled for retry")
	}

	// the verdict is final: a later conflicting result changes nothing
	e.emit(t, "", "capture.verified", captureID, `{"status":"rejected","reasons":["screen_recapture"],"verification":{},"attempts":0}`)
	e.emit(t, "", "user.created", userID, `{"phone":"+254791360805"}`) // marker: applied after the event above (different partition, so also poll)
	e.state(t, "users", userID, "phone_e164", "+254791360805")
	time.Sleep(100 * time.Millisecond)
	if st, _ := e.captureState(t, "verified"); st != "verified" {
		t.Fatalf("final verdict overwritten: %s", st)
	}
}

func TestMalformedVerdictsAreParked(t *testing.T) {
	e := newEnv(t)
	e.emit(t, "", "capture.accepted", captureID, acceptedPayload(sellerID))
	e.captureState(t, "accepted")
	bad := []string{
		`{"status":"approved","verification":{}}`,
		`{"status":"verified"}`,
		`{"status":"verified","verification":[]}`,
		`{"status":"pending_enrichment","verification":{},"attempts":1}`,
		`{"status":"verified","verification":{},"attempts":-1}`,
		`{"status":"verified","verification":{},"enrichment":"text"}`,
	}
	for _, b := range bad {
		e.emit(t, "", "capture.verified", captureID, b)
	}
	e.emit(t, "", "user.created", userID, `{"phone":"+254791360805"}`)
	e.state(t, "users", userID, "phone_e164", "+254791360805")
	for i := 0; i < 200 && len(e.mem.DeadLetters()) < len(bad); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(e.mem.DeadLetters()); n != len(bad) {
		t.Fatalf("dead letters = %d, want %d", n, len(bad))
	}
	e.captureState(t, "accepted") // none of them changed state
}

// Events can arrive out of order (retries, replays, different partitions). A swipe that happened
// earlier must never overwrite the buyer's later decision about the same listing.
func TestAStaleSwipeNeverOverwritesANewerOne(t *testing.T) {
	e := newEnv(t)
	action := func() (a string) {
		_ = e.st.DB.QueryRow(`SELECT action FROM swipes WHERE buyer_id = $1 AND listing_id = $2`, userID, listingID).Scan(&a)
		return
	}
	e.emitAt(t, "", "swipe.left", listingID, `{}`, e.clock.Add(30*time.Second)) // the later decision
	for i := 0; i < 200 && action() != "left"; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	e.emitAt(t, "", "swipe.right", listingID, `{}`, e.clock.Add(-60*time.Second)) // an older one, delivered late
	e.emit(t, "", "user.created", sellerID, `{"phone":"+254700000077"}`)          // marker: applied after the event above
	e.state(t, "users", sellerID, "phone_e164", "+254700000077")
	if a := action(); a != "left" {
		t.Fatalf("a stale right swipe overwrote the newer left swipe: action = %s", a)
	}
	// and the reverse order converges to the same answer
	e.emitAt(t, "", "swipe.right", listingID, `{}`, e.clock.Add(120*time.Second))
	for i := 0; i < 200 && action() != "right"; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if a := action(); a != "right" {
		t.Fatalf("a newer swipe must win: action = %s", a)
	}
}
