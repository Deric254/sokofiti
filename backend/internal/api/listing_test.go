package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/attest"
	"github.com/dericbi/sokofiti/backend/internal/capture"
	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
	"github.com/dericbi/sokofiti/backend/internal/listing"
	"github.com/dericbi/sokofiti/backend/internal/vision/visiontest"
)

// verified uploads a photo and waits until it is verified; returns the capture id.
func (h *harness) verified(access string, seed int) string {
	h.t.Helper()
	id := h.uploadOK(access, seed)
	h.awaitStatus(access, id, "verified")
	return id
}

// makeListing creates a draft from a fresh verified capture and returns its id.
func (h *harness) makeListing(access string, seed int, price int64) string {
	h.t.Helper()
	r := h.do("POST", "/v1/listings", access, map[string]any{"capture_id": h.verified(access, seed), "base_price_cents": price})
	h.wantStatus(r, 201, "create listing")
	return dig(r.Body, "listing", "id").(string)
}

func (h *harness) listingRow(id string) (status string, base, display int64, markup float64) {
	h.t.Helper()
	if err := h.st.DB.QueryRow(`SELECT status, base_price_cents, display_price_cents, markup_percent::FLOAT8 FROM listings WHERE id = $1`, id).
		Scan(&status, &base, &display, &markup); err != nil {
		h.t.Fatal(err)
	}
	return
}

func (h *harness) awaitListing(id, want string) {
	h.t.Helper()
	var st string
	for i := 0; i < 300; i++ {
		_ = h.st.DB.QueryRow(`SELECT status FROM listings WHERE id = $1`, id).Scan(&st)
		if st == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("listing never reached %q (last %q)", want, st)
}

// shotAt is a valid capture taken at the given position (EXIF GPS and claim agree).
func (h *harness) shotAt(nonce string, seed int, lat, lng float64) shot {
	taken := time.Now().Add(-10 * time.Second).In(eat)
	gps := [2]float64{lat, lng}
	img := capturetest.JPEG(capturetest.Options{Taken: wallOf(taken), GPS: &gps, Seed: seed, Scene: true})
	sum := sha256.Sum256(img)
	hash := hex.EncodeToString(sum[:])
	return shot{image: img, fields: map[string]string{"nonce": nonce, "sensor_hash": hash,
		"attestation_token": "dev-attestation:" + attest.Binding(nonce, hash), "exif_timestamp": taken.Format(time.RFC3339),
		"lat": fmtFloat(lat), "lng": fmtFloat(lng), "accuracy_m": "9.5"}}
}

func ftoa(f float64) string {
	return strings.TrimRight(strings.TrimRight(strings.Replace(fmtFloat(f), ",", ".", 1), "0"), ".")
}

func TestCreatePublishAndBuyerViewEndToEnd(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	cid := h.verified(access, 200)

	r := h.do("POST", "/v1/listings", access, map[string]any{"capture_id": cid, "base_price_cents": 3500000})
	h.wantStatus(r, 201, "create")
	l := r.Body["listing"].(map[string]any)
	id := l["id"].(string)
	if l["status"] != "draft" || l["category"] != "Electronics" || l["subcategory"] != "TVs" || l["condition"] != "used_good" ||
		l["title"] != "Samsung 55 Inch Smart LED Television" || l["base_price_cents"] != float64(3500000) {
		t.Fatalf("draft should be pre-filled from the AI suggestion: %v", l)
	}
	for _, secret := range []string{"display_price_cents", "price_cents", "markup_percent"} {
		if _, has := l[secret]; has {
			t.Fatalf("seller view leaks %q: the seller must only ever see the base price", secret)
		}
	}
	if st, base, display, markup := h.listingRow(id); st != "draft" || base != 3500000 || display != 3850000 || markup != 10 {
		t.Fatalf("row: %s base=%d display=%d markup=%v", st, base, display, markup)
	}
	if got := h.do("GET", "/v1/captures/"+cid, access, nil); dig(got.Body, "capture", "status") != "attached" {
		t.Fatalf("the photo must be spent once it backs a listing: %v", got.Body)
	}
	var proof string
	_ = h.st.DB.QueryRow(`SELECT proof_chain::TEXT FROM listings WHERE id = $1`, id).Scan(&proof)
	if !strings.Contains(proof, "vision_response") || !strings.Contains(proof, cid) {
		t.Fatalf("proof chain must carry the capture's full verification: %.200s", proof)
	}

	// a draft has no public image and is invisible to buyers
	_, buyer, _ := h.signup("Buyer")
	h.wantStatus(h.do("GET", "/v1/listings/"+id, buyer, nil), 404, "buyer sees a draft")
	h.wantStatus(h.do("GET", "/v1/listings/"+id+"/image", "", nil), 404, "draft image")

	pub := h.do("POST", "/v1/listings/"+id+"/publish", access, nil)
	h.wantStatus(pub, 200, "publish")
	pl := pub.Body["listing"].(map[string]any)
	if pl["status"] != "published" || pl["image_url"] != "/v1/listings/"+id+"/image" || pl["published_at"] == nil {
		t.Fatalf("published: %v", pl)
	}
	exp, _ := time.Parse(time.RFC3339, pl["expires_at"].(string))
	if d := time.Until(exp); d < 29*24*time.Hour || d > 30*24*time.Hour+time.Minute {
		t.Fatalf("expires in %v, want ~30 days", d)
	}

	// the buyer sees the display price and never the base price
	bv := h.do("GET", "/v1/listings/"+id, buyer, nil)
	h.wantStatus(bv, 200, "buyer view")
	b := bv.Body["listing"].(map[string]any)
	if b["price_cents"] != float64(3850000) || dig(b, "shop", "name") != "Kimbo Electronics" {
		t.Fatalf("buyer view: %v", b)
	}
	for _, hidden := range []string{"base_price_cents", "markup_percent", "status", "capture_id", "expires_at"} {
		if _, has := b[hidden]; has {
			t.Fatalf("buyer view leaks %q", hidden)
		}
	}

	// the public image is stripped: no EXIF, no GPS, bounded size; the private original is untouched
	img := h.rawGet("/v1/listings/"+id+"/image", "")
	if img.status != 200 || img.header.Get("Content-Type") != "image/jpeg" || !strings.Contains(img.header.Get("Cache-Control"), "public") {
		t.Fatalf("image: %d %v", img.status, img.header)
	}
	info, err := capture.Inspect(img.body)
	if err != nil || info.GPS != nil || info.HasTaken || strings.Contains(string(img.body), "Exif") || info.Width > 1024 || info.Height > 1024 {
		t.Fatalf("public image leaks metadata or is oversized: %+v %v", info, err)
	}
}

type rawResp struct {
	status int
	header http.Header
	body   []byte
}

func TestOneStepPublishAndSellerOverrides(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	r := h.do("POST", "/v1/listings", access, map[string]any{"capture_id": h.verified(access, 201), "base_price_cents": 1200000,
		"title": "  Samsung TV 55 inch, boxed  ", "description": "Barely used, with remote and wall bracket included.",
		"condition": "used_like_new", "publish": true})
	h.wantStatus(r, 201, "create+publish")
	l := r.Body["listing"].(map[string]any)
	if l["status"] != "published" || l["title"] != "Samsung TV 55 inch, boxed" || l["condition"] != "used_like_new" ||
		l["description"] != "Barely used, with remote and wall bracket included." || l["category"] != "Electronics" {
		t.Fatalf("seller input must win over the suggestion: %v", l)
	}
}

func TestCreateValidation(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	cid := h.verified(access, 202)
	post := func(body any) resp { return h.do("POST", "/v1/listings", access, body) }
	base := func(extra map[string]any) map[string]any {
		m := map[string]any{"capture_id": cid, "base_price_cents": 100000}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	for name, body := range map[string]any{
		"no price":                    map[string]any{"capture_id": cid},
		"zero price":                  base(map[string]any{"base_price_cents": 0}),
		"negative price":              base(map[string]any{"base_price_cents": -5}),
		"fractional price":            `{"capture_id":"` + cid + `","base_price_cents":1.5}`,
		"price over the ceiling":      base(map[string]any{"base_price_cents": int64(100_000_000_001)}),
		"bad capture id":              base(map[string]any{"capture_id": "nope"}),
		"unknown category":            base(map[string]any{"category": "Weapons", "subcategory": "Guns"}),
		"category without sub":        base(map[string]any{"category": "Electronics"}),
		"subcategory of another":      base(map[string]any{"category": "Electronics", "subcategory": "Shoes"}),
		"bad condition":               base(map[string]any{"condition": "mint"}),
		"control chars in title":      base(map[string]any{"title": "bad\x00title"}),
		"title too long":              base(map[string]any{"title": strings.Repeat("a", 121)}),
		"empty description":           base(map[string]any{"description": "   "}),
		"unknown field (mass-assign)": base(map[string]any{"status": "published"}),
		"client-set markup":           base(map[string]any{"markup_percent": 0}),
	} {
		if r := post(body); r.Status != 400 {
			t.Errorf("%s: got %d %v", name, r.Status, r.Body)
		}
	}
	h.wantStatus(post(base(nil)), 201, "the same capture still works after all those refusals")
}

func TestCaptureGating(t *testing.T) {
	h := newHarness(t)
	access := h.seller()

	// someone else's capture is invisible
	_, other, _ := h.signup("Other")
	mine := h.verified(access, 210)
	h.wantReject(h.do("POST", "/v1/listings", other, map[string]any{"capture_id": mine, "base_price_cents": 5000}), 403, "forbidden", "no shop")
	otherShop := h.seller()
	h.wantStatus(h.do("POST", "/v1/listings", otherShop, map[string]any{"capture_id": mine, "base_price_cents": 5000}), 404, "another seller's capture")

	// a photo can back exactly one listing
	h.wantStatus(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": mine, "base_price_cents": 5000}), 201, "first")
	h.wantReject(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": mine, "base_price_cents": 5000}), 409, "capture_used", "reuse")

	// still being checked
	h.llm.set(func(l *scriptedLLM) { l.down = true })
	pending := h.uploadOK(access, 211)
	h.awaitStatus(access, pending, "pending_enrichment")
	h.wantReject(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": pending, "base_price_cents": 5000}), 409, "not_ready", "pending")
	h.llm.set(func(l *scriptedLLM) { l.down = false })

	// rejected as a screen photo
	h.runner.Set(func(r *visiontest.Runner) { r.Moire = []float32{0.95} })
	rejected := dig(h.upload(access, h.screenShot(h.nonce(access), 212)).Body, "capture", "id").(string)
	h.awaitStatus(access, rejected, "rejected")
	h.wantReject(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": rejected, "base_price_cents": 5000}), 422, "capture_unusable", "rejected")
	h.runner.Set(func(r *visiontest.Runner) { r.Moire = []float32{0.05} })

	h.wantStatus(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": "ffffffff-ffff-4fff-8fff-ffffffffffff", "base_price_cents": 5000}), 404, "unknown capture")
}

func TestShopLocationRuleIsOneHundredMetres(t *testing.T) {
	h := newHarness(t)
	access := h.seller() // shop at -1.2186, 36.8856
	at := func(seed int, dLat float64) resp {
		n := h.nonce(access)
		up := h.upload(access, h.shotAt(n, seed, shopGPS[0]+dLat, shopGPS[1]))
		h.wantStatus(up, 201, "the capture gate itself does not check the shop")
		id := dig(up.Body, "capture", "id").(string)
		h.awaitStatus(access, id, "verified")
		return h.do("POST", "/v1/listings", access, map[string]any{"capture_id": id, "base_price_cents": 5000})
	}
	h.wantStatus(at(220, 0.00089), 201, "99 m from the shop")
	h.wantReject(at(221, 0.00091), 422, "location_too_far", "101 m from the shop")
	h.wantReject(at(222, 0.02), 422, "location_too_far", "2 km from the shop")
}

func TestCategoryChoiceIsCheckedAgainstWhatTheCameraSaw(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	// the detector saw a TV (0.9). The seller insists it is a handbag.
	r := h.do("POST", "/v1/listings", access, map[string]any{"capture_id": h.verified(access, 230), "base_price_cents": 5000,
		"category": "Fashion", "subcategory": "Bags", "publish": true})
	h.wantStatus(r, 201, "created")
	l := r.Body["listing"].(map[string]any)
	if l["status"] != "flagged" || !strings.Contains(l["message"].(string), "category") {
		t.Fatalf("a contradicted category must hold the listing (mismatch halts publication), even when publish was requested: %v", l)
	}
	id := l["id"].(string)
	h.wantReject(h.do("POST", "/v1/listings/"+id+"/publish", access, nil), 409, "invalid_state", "publish a flagged listing")
	var reason string
	_ = h.st.DB.QueryRow(`SELECT flag_reason FROM listings WHERE id = $1`, id).Scan(&reason)
	if reason != "category_mismatch" {
		t.Fatalf("flag reason %q", reason)
	}
}

func TestReviewCaptureCreatesAFlaggedListing(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	h.llm.set(func(l *scriptedLLM) { l.reply = "I cannot help with that" }) // unparseable twice: review, no suggestion
	cid := h.uploadOK(access, 240)
	h.awaitStatus(access, cid, "review")

	h.wantStatus(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": cid, "base_price_cents": 5000}), 400, "no suggestion and no details supplied")
	r := h.do("POST", "/v1/listings", access, map[string]any{"capture_id": cid, "base_price_cents": 5000, "title": "Samsung television set",
		"description": "A working 55 inch television with remote.", "category": "Electronics", "subcategory": "TVs", "condition": "used_good", "publish": true})
	h.wantStatus(r, 201, "manual details")
	l := r.Body["listing"].(map[string]any)
	if l["status"] != "flagged" || l["message"] == nil {
		t.Fatalf("a capture that needed review yields a flagged listing: %v", l)
	}
	id := l["id"].(string)
	h.wantStatus(h.do("DELETE", "/v1/listings/"+id, access, nil), 204, "a flagged listing can be deleted")
}

func TestEditingRecomputesPriceAndRechecksCategory(t *testing.T) {
	h := newHarness(t)
	h.srv.Listings = listing.Config{Markups: map[string]float64{"Home": 15}}
	access := h.seller()
	id := h.makeListing(access, 250, 3500000)
	h.wantStatus(h.do("POST", "/v1/listings/"+id+"/publish", access, nil), 200, "publish")

	p := h.do("PATCH", "/v1/listings/"+id, access, map[string]any{"base_price_cents": 3450000, "title": "Samsung 55 inch TV, price drop"})
	h.wantStatus(p, 200, "price edit")
	if st, base, display, markup := h.listingRow(id); st != "published" || base != 3450000 || display != 3795000 || markup != 10 {
		t.Fatalf("34,500 + 10%% must be 37,950: %s %d %d %v", st, base, display, markup)
	}
	for _, leak := range []string{"display_price_cents", "markup_percent"} {
		if _, has := p.Body["listing"].(map[string]any)[leak]; has {
			t.Fatalf("leaks %s", leak)
		}
	}

	// moving the item to a category with its own markup recomputes the price; the camera saw a TV, so it is held
	c := h.do("PATCH", "/v1/listings/"+id, access, map[string]any{"category": "Home", "subcategory": "Furniture"})
	h.wantStatus(c, 200, "category edit")
	if st, base, display, markup := h.listingRow(id); st != "flagged" || base != 3450000 || markup != 15 || display != 3967500 {
		t.Fatalf("34,500 + 15%% must be 39,675 and the listing held: %s %d %d %v", st, base, display, markup)
	}
	_, buyer, _ := h.signup("Buyer")
	h.wantStatus(h.do("GET", "/v1/listings/"+id, buyer, nil), 404, "a flagged listing disappears from buyers")

	h.wantStatus(h.do("PATCH", "/v1/listings/"+id, access, map[string]any{}), 400, "empty patch")
	h.wantStatus(h.do("PATCH", "/v1/listings/"+id, access, map[string]any{"base_price_cents": 0}), 400, "zero price")
	h.wantStatus(h.do("PATCH", "/v1/listings/"+id, access, `{"status":"published"}`), 400, "status is not editable")
	h.wantStatus(h.do("PATCH", "/v1/listings/"+id, buyer, map[string]any{"title": "Mine now"}), 404, "someone else's listing")
	h.wantStatus(h.do("PATCH", "/v1/listings/"+id, "", map[string]any{"title": "x"}), 401, "anonymous")
}

func TestSoldRenewAndDeleteLifecycle(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	_, buyer, _ := h.signup("Buyer")

	sold := h.makeListing(access, 260, 100000)
	h.wantReject(h.do("POST", "/v1/listings/"+sold+"/sold", access, nil), 409, "invalid_state", "sold from draft")
	h.wantStatus(h.do("POST", "/v1/listings/"+sold+"/publish", access, nil), 200, "publish")
	h.wantReject(h.do("POST", "/v1/listings/"+sold+"/publish", access, nil), 409, "invalid_state", "publish twice")
	r := h.do("POST", "/v1/listings/"+sold+"/sold", access, nil)
	h.wantStatus(r, 200, "mark sold")
	if dig(r.Body, "listing", "status") != "sold" || dig(r.Body, "listing", "sold_at") == nil {
		t.Fatalf("%v", r.Body)
	}
	h.wantStatus(h.do("GET", "/v1/listings/"+sold, buyer, nil), 404, "sold items leave the marketplace")
	h.wantReject(h.do("POST", "/v1/listings/"+sold+"/sold", access, nil), 409, "invalid_state", "sold twice")
	h.wantReject(h.do("POST", "/v1/listings/"+sold+"/renew", access, nil), 409, "invalid_state", "renew a sold item")
	h.wantReject(h.do("DELETE", "/v1/listings/"+sold, access, nil), 409, "invalid_state", "delete a sale record")
	h.wantReject(h.do("PATCH", "/v1/listings/"+sold, access, map[string]any{"title": "Edited after sale"}), 409, "invalid_state", "edit after sale")

	gone := h.makeListing(access, 261, 100000)
	h.wantStatus(h.do("POST", "/v1/listings/"+gone+"/publish", access, nil), 200, "publish")
	h.wantStatus(h.do("DELETE", "/v1/listings/"+gone, access, nil), 204, "delete")
	h.awaitListing(gone, "deleted")
	h.wantStatus(h.do("GET", "/v1/listings/"+gone, access, nil), 404, "owner sees a deleted listing")
	h.wantStatus(h.do("GET", "/v1/listings/"+gone, buyer, nil), 404, "buyer sees a deleted listing")
	h.wantStatus(h.rawGetStatus("/v1/listings/"+gone+"/image"), 404, "deleted listing image")
	h.wantStatus(h.do("DELETE", "/v1/listings/"+gone, access, nil), 404, "delete twice")
}

func TestExpiryAndRenewal(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	_, buyer, _ := h.signup("Buyer")
	id := h.makeListing(access, 270, 100000)
	h.wantStatus(h.do("POST", "/v1/listings/"+id+"/publish", access, nil), 200, "publish")

	// The database is shared with other runs, so only this listing is asserted on: a listing
	// that is not due must be left alone by the scheduler.
	if _, err := h.life.ExpireDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if st, _, _, _ := h.listingRow(id); st != "published" {
		t.Fatalf("the scheduler expired a listing that is not due: %s", st)
	}
	// the term ends: buyers stop seeing it at once, even before the scheduler has run
	if _, err := h.st.DB.Exec(`UPDATE listings SET expires_at = now() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	h.wantStatus(h.do("GET", "/v1/listings/"+id, buyer, nil), 404, "expired by the clock, before the scheduler")
	if n, err := h.life.ExpireDue(context.Background()); err != nil || n < 1 {
		t.Fatalf("ExpireDue = %d %v", n, err)
	}
	h.awaitListing(id, "expired")
	got := h.do("GET", "/v1/listings/"+id, access, nil)
	if dig(got.Body, "listing", "status") != "expired" {
		t.Fatalf("owners still see expired listings: %v", got.Body)
	}
	h.wantStatus(h.do("GET", "/v1/listings/"+id+"/image", "", nil), 404, "expired listing image")

	r := h.do("POST", "/v1/listings/"+id+"/renew", access, nil)
	h.wantStatus(r, 200, "relist")
	if dig(r.Body, "listing", "status") != "published" {
		t.Fatalf("%v", r.Body)
	}
	h.wantStatus(h.do("GET", "/v1/listings/"+id, buyer, nil), 200, "live again")

	// renewing a live listing pushes the end date out
	if _, err := h.st.DB.Exec(`UPDATE listings SET expires_at = now() + interval '1 day' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	r = h.do("POST", "/v1/listings/"+id+"/renew", access, nil)
	exp, _ := time.Parse(time.RFC3339, dig(r.Body, "listing", "expires_at").(string))
	if time.Until(exp) < 29*24*time.Hour {
		t.Fatalf("renewal did not extend the term: %v", exp)
	}
}

func TestShopActivationRule(t *testing.T) {
	h := newHarness(t)
	h.srv.Listings = listing.Config{RequireVerifiedSeller: true}
	access := h.seller() // pending, not yet verified
	cid := h.verified(access, 280)

	// an unactivated shop may save drafts but not go live, and a refused publish leaves no orphan draft
	h.wantReject(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": cid, "base_price_cents": 5000, "publish": true}), 403, "seller_not_verified", "publish while unverified")
	if r := h.do("GET", "/v1/sellers/me/listings", access, nil); len(r.Body["listings"].([]any)) != 0 {
		t.Fatalf("a refused publish must not leave a draft behind: %v", r.Body)
	}
	id := dig(h.do("POST", "/v1/listings", access, map[string]any{"capture_id": cid, "base_price_cents": 5000}).Body, "listing", "id").(string)
	h.wantReject(h.do("POST", "/v1/listings/"+id+"/publish", access, nil), 403, "seller_not_verified", "publish a draft")

	if _, err := h.st.DB.Exec(`UPDATE sellers SET status = 'verified' WHERE user_id = (SELECT user_id FROM sellers s JOIN listings l ON l.seller_id = s.id WHERE l.id = $1)`, id); err != nil {
		t.Fatal(err)
	}
	h.wantStatus(h.do("POST", "/v1/listings/"+id+"/publish", access, nil), 200, "publish once activated")
}

func TestMyListingsFilteringAndPagination(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	a := h.makeListing(access, 290, 100000)
	b := h.makeListing(access, 291, 200000)
	c := h.makeListing(access, 292, 300000)
	h.wantStatus(h.do("POST", "/v1/listings/"+b+"/publish", access, nil), 200, "publish b")
	h.wantStatus(h.do("DELETE", "/v1/listings/"+c, access, nil), 204, "delete c")
	h.awaitListing(c, "deleted")

	ids := func(r resp) []string {
		var out []string
		for _, x := range r.Body["listings"].([]any) {
			out = append(out, x.(map[string]any)["id"].(string))
		}
		return out
	}
	all := h.do("GET", "/v1/sellers/me/listings", access, nil)
	h.wantStatus(all, 200, "list")
	if got := ids(all); len(got) != 2 || got[0] != b || got[1] != a {
		t.Fatalf("newest first, deleted hidden: %v want [%s %s]", got, b, a)
	}
	if got := ids(h.do("GET", "/v1/sellers/me/listings?status=live", access, nil)); len(got) != 1 || got[0] != b {
		t.Fatalf("live: %v", got)
	}
	if got := ids(h.do("GET", "/v1/sellers/me/listings?status=draft", access, nil)); len(got) != 1 || got[0] != a {
		t.Fatalf("draft: %v", got)
	}
	if got := ids(h.do("GET", "/v1/sellers/me/listings?status=sold", access, nil)); len(got) != 0 {
		t.Fatalf("sold: %v", got)
	}

	p1 := h.do("GET", "/v1/sellers/me/listings?limit=1", access, nil)
	cur, _ := p1.Body["next_cursor"].(string)
	if got := ids(p1); len(got) != 1 || got[0] != b || cur == "" {
		t.Fatalf("page 1: %v cursor=%q", got, cur)
	}
	p2 := h.do("GET", "/v1/sellers/me/listings?limit=1&cursor="+cur, access, nil)
	if got := ids(p2); len(got) != 1 || got[0] != a || p2.Body["next_cursor"] != "" {
		t.Fatalf("page 2: %v %v", got, p2.Body["next_cursor"])
	}
	for _, q := range []string{"status=bogus", "limit=0", "limit=51", "limit=abc", "cursor=!!!", "cursor=" + "YWJj"} {
		h.wantStatus(h.do("GET", "/v1/sellers/me/listings?"+q, access, nil), 400, q)
	}
	_, nobody, _ := h.signup("Not a seller")
	h.wantStatus(h.do("GET", "/v1/sellers/me/listings", nobody, nil), 403, "buyers have no shop")

	// listings are private to their shop
	other := h.seller()
	if got := ids(h.do("GET", "/v1/sellers/me/listings", other, nil)); len(got) != 0 {
		t.Fatalf("another shop sees %v", got)
	}
}

func fmtFloat(f float64) string { return strconv.FormatFloat(f, 'f', 7, 64) }

// rawGet fetches a URL (optionally with a bearer token) without JSON decoding.
func (h *harness) rawGet(path, token string) rawResp {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.api.URL+path, nil)
	req.Header.Set("X-Test-IP", "ip-"+event.NewUUID())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	r, err := h.api.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return rawResp{status: r.StatusCode, header: r.Header, body: b}
}

// rawGetStatus is rawGet reduced to a resp, so it can be used with wantStatus.
func (h *harness) rawGetStatus(path string) resp {
	r := h.rawGet(path, "")
	return resp{Status: r.status, Header: r.header}
}

func TestConfiguredMarkupAppliesWhenTheListingIsCreated(t *testing.T) {
	h := newHarness(t)
	h.srv.Listings = listing.Config{Markups: map[string]float64{"Electronics": 8}}
	access := h.seller()
	id := h.makeListing(access, 300, 3500000)
	if _, base, display, markup := h.listingRow(id); base != 3500000 || markup != 8 || display != 3780000 {
		t.Fatalf("KES 35,000 + 8%% must be 37,800: base=%d display=%d markup=%v", base, display, markup)
	}
}

// Two requests race to turn one photo into a listing: exactly one wins, the loser is told plainly,
// and only one listing exists afterwards.
func TestConcurrentCreatesFromOnePhotoYieldOneListing(t *testing.T) {
	h := newHarness(t)
	access := h.seller()
	cid := h.verified(access, 310)
	results := make(chan resp, 2)
	for i := 0; i < 2; i++ {
		go func() {
			results <- h.do("POST", "/v1/listings", access, map[string]any{"capture_id": cid, "base_price_cents": 5000})
		}()
	}
	a, b := <-results, <-results
	won, lost := a, b
	if a.Status != 201 {
		won, lost = b, a
	}
	if won.Status != 201 || lost.Status != 409 || errCode(lost) != "capture_used" {
		t.Fatalf("want one 201 and one 409 capture_used, got %d (%v) and %d (%v)", a.Status, a.Body, b.Status, b.Body)
	}
	var n int
	_ = h.st.DB.QueryRow(`SELECT count(*) FROM listings WHERE capture_id = $1`, cid).Scan(&n)
	if n != 1 {
		t.Fatalf("%d listings back one photo", n)
	}
}
