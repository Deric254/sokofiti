package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/attest"
	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
	"github.com/dericbi/sokofiti/backend/internal/vision/visiontest"
)

// uploadOK uploads a good photo and returns the capture id.
func (h *harness) uploadOK(access string, seed int) string {
	h.t.Helper()
	r := h.upload(access, h.goodShot(h.nonce(access), seed, 10*time.Second))
	h.wantStatus(r, 201, "upload")
	return dig(r.Body, "capture", "id").(string)
}

// awaitStatus waits (by polling the database, not the rate-limited API) until the capture reaches
// the wanted status, then fetches it through the API once.
func (h *harness) awaitStatus(access, id, want string) resp {
	h.t.Helper()
	var st string
	for i := 0; i < 400; i++ {
		_ = h.st.DB.QueryRow(`SELECT status FROM captures WHERE id = $1`, id).Scan(&st)
		if st == want {
			r := h.do("GET", "/v1/captures/"+id, access, nil)
			h.wantStatus(r, 200, "get capture")
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("capture never reached %q (last status %q)", want, st)
	return resp{}
}

func (h *harness) awaitAttempts(id string, want int) {
	h.t.Helper()
	var n int
	for i := 0; i < 400; i++ {
		_ = h.st.DB.QueryRow(`SELECT attempts FROM captures WHERE id = $1`, id).Scan(&n)
		if n >= want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("attempts never reached %d (at %d)", want, n)
}

// screenShot is a valid, fresh, on-location upload whose pixels are a photographed screen.
func (h *harness) screenShot(nonce string, seed int) shot {
	taken := time.Now().Add(-10 * time.Second).In(eat)
	img := capturetest.JPEG(capturetest.Options{Taken: wallOf(taken), GPS: &shopGPS, Seed: seed, Screen: true})
	sum := sha256.Sum256(img)
	hash := hex.EncodeToString(sum[:])
	return shot{image: img, fields: map[string]string{"nonce": nonce, "sensor_hash": hash,
		"attestation_token": "dev-attestation:" + attest.Binding(nonce, hash), "exif_timestamp": taken.Format(time.RFC3339),
		"lat": "-1.2186", "lng": "36.8856", "accuracy_m": "9.5"}}
}

func TestUploadIsVerifiedAndEnrichedEndToEnd(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	id := h.uploadOK(access, 100)

	r := h.awaitStatus(access, id, "verified")
	if dig(r.Body, "message") != "Your photo is verified." {
		t.Fatalf("message: %v", r.Body["message"])
	}
	e := dig(r.Body, "capture", "enrichment").(map[string]any)
	if e["category"] != "Electronics" || e["subcategory"] != "TVs" || e["provider"] != "groq" || e["confidence"] != 0.92 {
		t.Fatalf("enrichment: %v", e)
	}
	var verification []byte
	if err := h.st.DB.QueryRow(`SELECT verification FROM captures WHERE id = $1`, id).Scan(&verification); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"moire"`, `"yolo"`, `"consistency"`, `"vision_response"`, `"decision"`, `"timings_ms"`} {
		if !strings.Contains(string(verification), key) {
			t.Errorf("proof chain lacks %s: %s", key, verification)
		}
	}
	if _, has := r.Body["capture"].(map[string]any)["verification"]; has {
		t.Fatal("internal scores must not be exposed to sellers")
	}
	if h.llm.callCount() != 1 {
		t.Fatalf("llm calls = %d", h.llm.callCount())
	}
}

func TestScreenPhotoIsRejectedWithoutSpendingOnTheLLM(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	h.runner.Set(func(r *visiontest.Runner) { r.Moire = []float32{0.93} })
	n := h.nonce(access)
	r := h.upload(access, h.screenShot(n, 101))
	h.wantStatus(r, 201, "the capture gate accepts it: it is a live, fresh, attested photo")
	id := dig(r.Body, "capture", "id").(string)

	got := h.awaitStatus(access, id, "rejected")
	if !strings.Contains(dig(got.Body, "message").(string), "photo of a screen") {
		t.Fatalf("message: %v", got.Body["message"])
	}
	if h.llm.callCount() != 0 {
		t.Fatalf("a rejected screen photo cost %d llm calls", h.llm.callCount())
	}
	if dig(got.Body, "capture", "enrichment") != nil {
		t.Fatal("rejected capture exposes enrichment")
	}
}

func TestHeuristicAloneFlagsAScreenForReviewButNeverRejects(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	// the model says "natural" (0.05) but the photo is a simulated screen: only the heuristic objects
	id := dig(h.upload(access, h.screenShot(h.nonce(access), 102)).Body, "capture", "id").(string)
	got := h.awaitStatus(access, id, "review")
	reasons, _ := dig(got.Body, "capture", "reasons").([]any)
	if len(reasons) == 0 || reasons[0] != "possible_screen_recapture" {
		t.Fatalf("reasons: %v", got.Body)
	}
}

func TestOutageRetriesThenVerifies(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	h.llm.set(func(l *scriptedLLM) { l.down = true })
	id := h.uploadOK(access, 103)

	got := h.awaitStatus(access, id, "pending_enrichment")
	if dig(got.Body, "message") != "We are checking your photo." {
		t.Fatalf("message: %v", got.Body["message"])
	}
	// not yet due: this capture must be left alone (the database is shared, so only it is asserted on)
	if _, err := h.verify.RetryDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	var early int
	_ = h.st.DB.QueryRow(`SELECT attempts FROM captures WHERE id = $1`, id).Scan(&early)
	if early != 1 {
		t.Fatalf("retried before it was due: attempts = %d", early)
	}
	h.llm.set(func(l *scriptedLLM) { l.down = false })
	h.skew.Store(6 * 60) // six minutes later
	if n, err := h.verify.RetryDue(context.Background()); err != nil || n < 1 {
		t.Fatalf("RetryDue = %d, %v", n, err)
	}
	h.awaitStatus(access, id, "verified")
	var attempts int
	_ = h.st.DB.QueryRow(`SELECT attempts FROM captures WHERE id = $1`, id).Scan(&attempts)
	if attempts != 1 {
		t.Fatalf("attempts = %d", attempts)
	}
}

func TestOutageForAnHourEndsInFailure(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	h.llm.set(func(l *scriptedLLM) { l.down = true })
	id := h.uploadOK(access, 104)
	h.awaitStatus(access, id, "pending_enrichment")
	for i := 1; i < 12; i++ {
		h.skew.Add(6 * 60)
		if n, _ := h.verify.RetryDue(context.Background()); n < 1 {
			t.Fatalf("retry %d processed %d", i, n)
		}
		h.awaitAttempts(id, i+1) // results apply asynchronously: wait for this one before the next retry
	}
	h.awaitStatus(access, id, "enrichment_failed")
	got := h.do("GET", "/v1/captures/"+id, access, nil)
	if !strings.Contains(dig(got.Body, "message").(string), "take it again") {
		t.Fatalf("message: %v", got.Body["message"])
	}
	h.skew.Add(6 * 60)
	_, _ = h.verify.RetryDue(context.Background())
	time.Sleep(150 * time.Millisecond)
	var attempts int
	_ = h.st.DB.QueryRow(`SELECT attempts FROM captures WHERE id = $1`, id).Scan(&attempts)
	if attempts != 12 {
		t.Fatalf("a failed capture was retried again: attempts = %d", attempts)
	}
}

func TestRedeliveredAcceptedEventDoesNotPayTwice(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	id := h.uploadOK(access, 105)
	h.awaitStatus(access, id, "verified")
	before := h.llm.callCount()
	for _, raw := range h.events.ofType("capture.accepted") {
		if err := h.verify.Handle(context.Background(), nil, raw); err != nil {
			t.Fatal(err)
		}
	}
	if h.llm.callCount() != before {
		t.Fatalf("redelivery triggered %d extra llm calls", h.llm.callCount()-before)
	}
}

func TestVerdictIsFinalAndCapturesArePrivate(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	id := h.uploadOK(access, 106)
	h.awaitStatus(access, id, "verified")

	// a late, conflicting verdict (e.g. a duplicate worker) cannot overwrite the final one
	h.runner.Set(func(r *visiontest.Runner) { r.Moire = []float32{0.99} })
	var accepted []byte
	for _, raw := range h.events.ofType("capture.accepted") {
		accepted = raw
	}
	if _, err := h.st.DB.Exec(`UPDATE captures SET status = 'accepted' WHERE id = $1`, id); err != nil { // simulate the race
		t.Fatal(err)
	}
	if err := h.verify.Handle(context.Background(), nil, accepted); err != nil {
		t.Fatal(err)
	}
	h.awaitStatus(access, id, "rejected")
	// Rewriting a rejected capture back to verified is an illegal transition the database now refuses (captures_guard),
	// so this setup step switches triggers off for its own transaction: the test is simulating tampering.
	if _, err := h.st.DB.Exec(`SET LOCAL session_replication_role = replica; UPDATE captures SET status = 'verified' WHERE id = '` + id + `'`); err != nil {
		t.Fatal(err)
	}
	if err := h.verify.Handle(context.Background(), nil, accepted); err != nil { // verified is final: skipped
		t.Fatal(err)
	}
	var st string
	_ = h.st.DB.QueryRow(`SELECT status FROM captures WHERE id = $1`, id).Scan(&st)
	if st != "verified" {
		t.Fatalf("final verdict was overwritten: %s", st)
	}

	_, other, _ := h.signup("Other")
	h.wantStatus(h.do("GET", "/v1/captures/"+id, other, nil), 404, "someone else's capture")
	h.wantStatus(h.do("GET", "/v1/captures/not-a-uuid", access, nil), 400, "bad id")
	h.wantStatus(h.do("GET", "/v1/captures/"+id, "", nil), 401, "anonymous")
}

func (h *harness) corruptImage(captureID string) {
	h.t.Helper()
	var key string
	if err := h.st.DB.QueryRow(`SELECT image_key FROM captures WHERE id = $1`, captureID).Scan(&key); err != nil {
		h.t.Fatal(err)
	}
	if err := h.blobs.Put(context.Background(), key, "image/jpeg", []byte("this is not a jpeg")); err != nil {
		h.t.Fatal(err)
	}
}

// A capture that can never be processed must reach a terminal state, not sit at the head of the
// retry queue forever starving the healthy captures behind it.
func TestUnprocessableCaptureFailsWithoutStarvingItsNeighbour(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	h.llm.set(func(l *scriptedLLM) { l.down = true })
	broken := h.uploadOK(access, 400)
	healthy := h.uploadOK(access, 401)
	h.awaitStatus(access, broken, "pending_enrichment")
	h.awaitStatus(access, healthy, "pending_enrichment")

	h.corruptImage(broken)
	h.llm.set(func(l *scriptedLLM) { l.down = false })
	h.skew.Add(6 * 60)
	if n, err := h.verify.RetryDue(context.Background()); err != nil || n < 2 {
		t.Fatalf("both captures must be handled in one pass: %d %v", n, err)
	}
	got := h.awaitStatus(access, broken, "enrichment_failed")
	if !strings.Contains(dig(got.Body, "message").(string), "take it again") {
		t.Fatalf("message: %v", got.Body["message"])
	}
	var reasons string
	_ = h.st.DB.QueryRow(`SELECT reasons::TEXT FROM captures WHERE id = $1`, broken).Scan(&reasons)
	if !strings.Contains(reasons, "processing_error") {
		t.Fatalf("reasons: %s", reasons)
	}
	h.awaitStatus(access, healthy, "verified")

	// and it is not retried again
	before := h.llm.callCount()
	h.skew.Add(6 * 60)
	_, _ = h.verify.RetryDue(context.Background())
	time.Sleep(150 * time.Millisecond)
	if h.llm.callCount() != before {
		t.Fatal("a failed capture is still being retried")
	}
}

func TestCorruptImageOnFirstAttemptIsReportedNotLost(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	id := h.uploadOK(access, 402)
	h.awaitStatus(access, id, "verified")

	// replay the accepted event for a capture whose stored image has since been corrupted
	var accepted []byte
	for _, raw := range h.events.ofType("capture.accepted") {
		if strings.Contains(string(raw), id) {
			accepted = raw
		}
	}
	if accepted == nil {
		t.Fatal("no capture.accepted event recorded")
	}
	if _, err := h.st.DB.Exec(`UPDATE captures SET status = 'accepted' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	h.corruptImage(id)
	if err := h.verify.Handle(context.Background(), nil, accepted); err != nil {
		t.Fatalf("an unprocessable capture is reported, not retried by the consumer: %v", err)
	}
	h.awaitStatus(access, id, "enrichment_failed")
}
