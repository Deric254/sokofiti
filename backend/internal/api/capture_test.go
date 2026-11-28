package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/attest"
	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
	"github.com/dericbi/sokofiti/backend/internal/event"
)

var (
	eat     = time.FixedZone("EAT", 3*3600)
	shopGPS = [2]float64{-1.2186, 36.8856}
	wallOf  = func(t time.Time) *time.Time {
		w := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
		return &w
	}
	allField = []string{"image", "nonce", "attestation_token", "sensor_hash", "exif_timestamp", "lat", "lng", "accuracy_m"}
)

// seller signs up and registers a shop; returns the access token.
func (h *harness) seller() string {
	h.t.Helper()
	_, access, _ := h.signup("Seller")
	h.wantStatus(h.do("POST", "/v1/sellers/register", access, map[string]any{"shop_name": "Kimbo Electronics", "lat": shopGPS[0], "lng": shopGPS[1]}), 201, "register shop")
	return access
}

func (h *harness) nonce(access string) string {
	h.t.Helper()
	r := h.do("POST", "/v1/capture/nonce", access, nil)
	h.wantStatus(r, 200, "nonce")
	return r.Body["nonce"].(string)
}

// shot is a complete, valid upload; tests mutate fields to model attacks.
type shot struct {
	fields map[string]string
	image  []byte
}

func (h *harness) goodShot(nonce string, seed int, takenAgo time.Duration) shot {
	taken := time.Now().Add(-takenAgo).In(eat)
	img := capturetest.JPEG(capturetest.Options{Taken: wallOf(taken), GPS: &shopGPS, Seed: seed, Scene: true})
	sum := sha256.Sum256(img)
	hash := hex.EncodeToString(sum[:])
	return shot{image: img, fields: map[string]string{
		"nonce": nonce, "sensor_hash": hash, "attestation_token": "dev-attestation:" + attest.Binding(nonce, hash),
		"exif_timestamp": taken.Format(time.RFC3339), "lat": "-1.2186", "lng": "36.8856", "accuracy_m": "9.5"}}
}

func (h *harness) upload(access string, s shot, drop ...string) resp {
	h.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	skip := map[string]bool{}
	for _, d := range drop {
		skip[d] = true
	}
	for k, v := range s.fields {
		if !skip[k] {
			_ = mw.WriteField(k, v)
		}
	}
	if !skip["image"] {
		fw, _ := mw.CreateFormFile("image", "capture.jpg")
		_, _ = fw.Write(s.image)
	}
	_ = mw.Close()
	return h.rawUpload(access, mw.FormDataContentType(), buf.Bytes())
}

func (h *harness) rawUpload(access, contentType string, body []byte) resp {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.api.URL+"/v1/listings/upload", bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("X-Test-IP", "ip-"+event.NewUUID())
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

func errCode(r resp) string {
	if c, ok := dig(r.Body, "error", "code").(string); ok {
		return c
	}
	return ""
}

func (h *harness) wantReject(r resp, status int, code, what string) {
	h.t.Helper()
	if r.Status != status || errCode(r) != code {
		h.t.Fatalf("%s: got %d/%q want %d/%q: %v", what, r.Status, errCode(r), status, code, r.Body)
	}
}

func TestCaptureHappyPath(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	n := h.nonce(access)
	s := h.goodShot(n, 1, 20*time.Second)

	r := h.upload(access, s)
	h.wantStatus(r, 201, "upload")
	id := dig(r.Body, "capture", "id").(string)
	// the verifier runs concurrently, so the capture may already be verified by the time the response is built
	if st := dig(r.Body, "capture", "status"); (st != "accepted" && st != "verified") || dig(r.Body, "capture", "width") != float64(800) {
		t.Fatalf("capture: %v", r.Body)
	}

	var key string
	var proof []byte
	if err := h.st.DB.QueryRow(`SELECT image_key, proof FROM captures WHERE id = $1`, id).Scan(&key, &proof); err != nil {
		t.Fatal(err)
	}
	stored, err := h.blobs.Get(context.Background(), key)
	if err != nil || !bytes.Equal(stored, s.image) {
		t.Fatalf("stored image differs from upload: %v", err)
	}
	var p map[string]any
	_ = json.Unmarshal(proof, &p)
	if dig(p, "attestation", "provider") != "dev" || dig(p, "exif", "has_gps") != true || dig(p, "nonce_issued_at") == nil {
		t.Fatalf("proof chain incomplete: %s", proof)
	}
	if strings.Contains(string(proof), "dev-attestation:") {
		t.Fatal("raw attestation token must never be stored")
	}
}

func TestNonceGate(t *testing.T) {
	h := newHarness(t)
	access := h.seller()

	h.wantStatus(h.upload(access, h.goodShot(h.nonce(access), 2, time.Second)), 201, "first use")

	// replay of a consumed nonce, even with a fresh valid photo
	used := h.nonce(access)
	h.wantStatus(h.upload(access, h.goodShot(used, 3, time.Second)), 201, "use nonce")
	h.wantReject(h.upload(access, h.goodShot(used, 4, time.Second)), 403, "invalid_nonce", "replayed nonce")

	// nonce that was never issued, and a missing one
	h.wantReject(h.upload(access, h.goodShot(event.NewUUID(), 5, time.Second)), 403, "invalid_nonce", "unissued nonce")
	h.wantReject(h.upload(access, h.goodShot("x", 5, time.Second), "nonce"), 400, "bad_request", "no nonce")

	// another seller cannot use my nonce, and attempting it burns it
	mine := h.nonce(access)
	other := h.seller()
	h.wantReject(h.upload(other, h.goodShot(mine, 6, time.Second)), 403, "invalid_nonce", "stolen nonce")
	h.wantReject(h.upload(access, h.goodShot(mine, 7, time.Second)), 403, "invalid_nonce", "nonce survived theft attempt")

	// any failure after the nonce check burns it
	n := h.nonce(access)
	h.wantReject(h.upload(access, h.goodShot(n, 8, 6*time.Minute)), 422, "stale_photo", "stale")
	h.wantReject(h.upload(access, h.goodShot(n, 9, time.Second)), 403, "invalid_nonce", "nonce reusable after a failed upload")
}

func TestPhotoRejections(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	fresh := func(seed int, mutate func(*shot)) resp {
		s := h.goodShot(h.nonce(access), seed, 10*time.Second)
		if mutate != nil {
			mutate(&s)
		}
		return h.upload(access, s)
	}
	rehash := func(s *shot) {
		sum := sha256.Sum256(s.image)
		s.fields["sensor_hash"] = hex.EncodeToString(sum[:])
		s.fields["attestation_token"] = "dev-attestation:" + attest.Binding(s.fields["nonce"], s.fields["sensor_hash"])
	}

	h.wantReject(fresh(10, func(s *shot) { s.fields["sensor_hash"] = strings.Repeat("a", 64) }), 422, "hash_mismatch", "hash of another image")
	h.wantReject(fresh(11, func(s *shot) { s.image = []byte("not an image at all"); rehash(s) }), 422, "not_jpeg", "not a jpeg")
	// a gallery photo from two days ago (EXIF intact) and a screenshot (no EXIF at all)
	old := time.Now().Add(-48 * time.Hour).In(eat)
	h.wantReject(fresh(12, func(s *shot) {
		s.image = capturetest.JPEG(capturetest.Options{Taken: wallOf(old), GPS: &shopGPS, Seed: 12})
		s.fields["exif_timestamp"] = old.Format(time.RFC3339)
		rehash(s)
	}), 422, "stale_photo", "old gallery photo")
	h.wantReject(fresh(13, func(s *shot) { s.image = capturetest.JPEG(capturetest.Options{Seed: 13}); rehash(s) }), 422, "exif_missing", "screenshot without EXIF")
	// the client lies about the time: claims "now" for a photo whose EXIF says otherwise
	h.wantReject(fresh(14, func(s *shot) {
		s.image = capturetest.JPEG(capturetest.Options{Taken: wallOf(old), GPS: &shopGPS, Seed: 14})
		rehash(s)
	}), 422, "exif_mismatch", "forged timestamp claim")
	h.wantReject(fresh(15, func(s *shot) { s.fields["lat"], s.fields["lng"] = "-1.0", "37.2" }), 422, "gps_mismatch", "spoofed GPS")
	h.wantReject(fresh(16, func(s *shot) { s.fields["accuracy_m"] = "400" }), 422, "gps_inaccurate", "poor GPS fix")
	h.wantReject(fresh(17, func(s *shot) { s.fields["accuracy_m"] = "abc" }), 400, "bad_request", "non-numeric accuracy")
	h.wantReject(fresh(18, func(s *shot) { s.fields["exif_timestamp"] = "yesterday" }), 400, "bad_request", "bad timestamp format")
}

func TestAttestationAndDuplicates(t *testing.T) {
	h := newHarness(t)
	access := h.seller()

	bad := h.goodShot(h.nonce(access), 20, time.Second)
	bad.fields["attestation_token"] = "dev-attestation:" + attest.Binding("someone-elses-nonce", bad.fields["sensor_hash"])
	h.wantReject(h.upload(access, bad), 403, "attestation_failed", "attestation bound to another capture")

	h.attest.down.Store(true)
	h.wantReject(h.upload(access, h.goodShot(h.nonce(access), 21, time.Second)), 503, "unavailable", "attestation provider outage is retryable, not a rejection")
	h.attest.down.Store(false)
	if h.blobs.Len() != 0 {
		t.Fatalf("%d blobs stored despite no accepted capture", h.blobs.Len())
	}

	first := h.goodShot(h.nonce(access), 22, time.Second)
	h.wantStatus(h.upload(access, first), 201, "first upload")
	// the very same photo bytes, fresh nonce, correctly bound attestation: must still be refused
	n2 := h.nonce(access)
	replay := shot{image: first.image, fields: map[string]string{}}
	for k, v := range first.fields {
		replay.fields[k] = v
	}
	replay.fields["nonce"] = n2
	replay.fields["attestation_token"] = "dev-attestation:" + attest.Binding(n2, replay.fields["sensor_hash"])
	h.wantReject(h.upload(access, replay), 409, "duplicate_image", "same photo twice")
}

func TestCaptureAuthorisation(t *testing.T) {
	h := newHarness(t)
	_, buyer, _ := h.signup("Just a buyer")
	h.wantReject(h.do("POST", "/v1/capture/nonce", buyer, nil), 403, "forbidden", "buyer without shop gets a nonce")
	h.wantStatus(h.do("POST", "/v1/capture/nonce", "", nil), 401, "anonymous nonce")
	h.wantReject(h.upload(buyer, h.goodShot(event.NewUUID(), 30, time.Second)), 403, "forbidden", "buyer uploads")
	h.wantStatus(h.rawUpload("", "multipart/form-data; boundary=x", nil), 401, "anonymous upload")
}

func TestMultipartAbuse(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	good := func(seed int) shot { return h.goodShot(h.nonce(access), seed, time.Second) }

	h.wantReject(h.upload(access, good(40), "image"), 400, "bad_request", "no image")
	for _, f := range allField[1:] {
		h.wantReject(h.upload(access, good(41), f), 400, "bad_request", "missing "+f)
	}
	extra := good(42)
	extra.fields["is_admin"] = "true"
	h.wantReject(h.upload(access, extra), 400, "bad_request", "unknown field")
	h.wantReject(h.rawUpload(access, "application/json", []byte(`{}`)), 415, "unsupported_media_type", "json body")

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("nonce", "a")
	_ = mw.WriteField("nonce", "b")
	_ = mw.Close()
	h.wantReject(h.rawUpload(access, mw.FormDataContentType(), buf.Bytes()), 400, "bad_request", "duplicate field")

	huge := good(43)
	huge.image = bytes.Repeat([]byte{0xFF}, 9<<20)
	h.wantReject(h.upload(access, huge), 413, "too_large", "9 MB image")
}

func TestSuspendedShopCannotCapture(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	n := h.nonce(access) // issued while in good standing
	me := h.do("GET", "/v1/auth/me", access, nil)
	h.wantStatus(me, 200, "me")
	if _, err := h.st.DB.Exec(`UPDATE sellers SET status = 'suspended' WHERE id = $1`, dig(me.Body, "seller", "id")); err != nil {
		t.Fatal(err)
	}
	h.wantReject(h.do("POST", "/v1/capture/nonce", access, nil), 403, "forbidden", "suspended nonce")
	h.wantReject(h.upload(access, h.goodShot(n, 50, time.Second)), 403, "forbidden", "suspended upload")
}
