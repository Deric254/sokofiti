package api_test

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"math"
	"math/rand"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"
)

type place struct{ lat, lng float64 }

// randomBase picks a location no other test (or leftover row) uses, so "what is nearby" is exact.
func randomBase() place {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	return place{lat: -60 + r.Float64()*120, lng: -170 + r.Float64()*340}
}

func (p place) north(metres float64) place { return place{p.lat + metres/111195, p.lng} }

// sellerAt registers a seller whose shop is at p.
func (h *harness) sellerAt(p place) string {
	h.t.Helper()
	_, access, _ := h.signup("Shop")
	h.wantStatus(h.do("POST", "/v1/sellers/register", access, map[string]any{"shop_name": "Shop " + fmt.Sprint(h.seq), "lat": p.lat, "lng": p.lng}), 201, "register shop")
	return access
}

// publishedAt creates a live listing for a seller at p through the real capture -> verify -> create flow.
func (h *harness) publishedAt(access string, p place, seed int) string {
	h.t.Helper()
	up := h.upload(access, h.shotAt(h.nonce(access), seed, p.lat, p.lng))
	h.wantStatus(up, 201, "upload")
	cid := dig(up.Body, "capture", "id").(string)
	h.awaitStatus(access, cid, "verified")
	r := h.do("POST", "/v1/listings", access, map[string]any{"capture_id": cid, "base_price_cents": 3500000, "publish": true})
	h.wantStatus(r, 201, "create+publish")
	if dig(r.Body, "listing", "status") != "published" {
		h.t.Fatalf("not published: %v", r.Body)
	}
	return dig(r.Body, "listing", "id").(string)
}

func (h *harness) getDeck(access string, at place, radius int, cursor string) resp {
	h.t.Helper()
	q := url.Values{"lat": {fmt.Sprint(at.lat)}, "lng": {fmt.Sprint(at.lng)}}
	if radius > 0 {
		q.Set("radius", fmt.Sprint(radius))
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	return h.do("GET", "/v1/deck?"+q.Encode(), access, nil)
}

func cardIDs(r resp) []string {
	var ids []string
	cards, _ := r.Body["cards"].([]any)
	for _, c := range cards {
		ids = append(ids, c.(map[string]any)["id"].(string))
	}
	return ids
}

func has(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func (h *harness) impressions(listingID string) (n int) {
	_ = h.st.DB.QueryRow(`SELECT impressions FROM listings WHERE id = $1`, listingID).Scan(&n)
	return
}

func (h *harness) awaitCount(query string, args []any, want int) {
	h.t.Helper()
	var n int
	for i := 0; i < 300; i++ {
		_ = h.st.DB.QueryRow(query, args...).Scan(&n)
		if n == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("%s: count = %d, want %d", query, n, want)
}

func TestDeckShowsNearbyListingsAndHidesOwnAndFarOnes(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	a := h.publishedAt(h.sellerAt(base.north(222)), base.north(222), 500)
	b := h.publishedAt(h.sellerAt(base.north(778)), base.north(778), 501)
	c := h.publishedAt(h.sellerAt(base.north(1334)), base.north(1334), 502)
	far := h.publishedAt(h.sellerAt(base.north(33000)), base.north(33000), 503)
	ownerAccess := h.sellerAt(base.north(50))
	own := h.publishedAt(ownerAccess, base.north(50), 504)

	_, buyer, _ := h.signup("Buyer")
	r := h.getDeck(buyer, base, 2000, "")
	h.wantStatus(r, 200, "deck")
	ids := cardIDs(r)
	for _, want := range []string{a, b, c, own} {
		if !has(ids, want) {
			t.Fatalf("nearby listing %s missing from %v", want, ids)
		}
	}
	if has(ids, far) {
		t.Fatal("a listing 33 km away appeared in a 2 km deck")
	}
	if r.Header.Get("X-Cache") == "hit" {
		t.Fatal("first request cannot be a cache hit")
	}

	// the owner never sees their own listing
	if own2 := cardIDs(h.getDeck(ownerAccess, base, 2000, "")); has(own2, own) || !has(own2, a) {
		t.Fatalf("owner's deck: %v", own2)
	}

	// a card carries what the app needs and nothing about how it was chosen
	first := r.Body["cards"].([]any)[0].(map[string]any)
	for _, k := range []string{"id", "title", "price_cents", "category", "condition", "distance_m", "image_url", "shop"} {
		if _, ok := first[k]; !ok {
			t.Errorf("card lacks %q: %v", k, first)
		}
	}
	for _, leak := range []string{"score", "slot_type", "boost", "base_price_cents", "markup_percent", "seller_id", "lat", "lng"} {
		if _, ok := first[leak]; ok {
			t.Errorf("card leaks %q", leak)
		}
	}
	if first["price_cents"] != float64(3850000) {
		t.Errorf("buyers see the display price: %v", first["price_cents"])
	}
}

func TestDeckDistancesAreAccurate(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	id := h.publishedAt(h.sellerAt(base.north(1000)), base.north(1000), 510)
	_, buyer, _ := h.signup("Buyer")
	for _, c := range h.getDeck(buyer, base, 2000, "").Body["cards"].([]any) {
		m := c.(map[string]any)
		if m["id"] == id {
			if d := m["distance_m"].(float64); math.Abs(d-1000) > 15 {
				t.Fatalf("distance %.0f m, want ~1000 (rounded to 10 m)", d)
			}
			if int(m["distance_m"].(float64))%10 != 0 {
				t.Fatal("distance should be rounded to 10 m")
			}
			return
		}
	}
	t.Fatal("listing not in deck")
}

func TestRadiusSettingAndValidation(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	near := h.publishedAt(h.sellerAt(base.north(300)), base.north(300), 520)
	mid := h.publishedAt(h.sellerAt(base.north(3000)), base.north(3000), 521)
	fresh := func() string { _, a, _ := h.signup("Buyer"); return a } // a card served to a buyer is not dealt to them again

	if ids := cardIDs(h.getDeck(fresh(), base, 500, "")); !has(ids, near) || has(ids, mid) {
		t.Fatalf("500 m: %v", ids)
	}
	if ids := cardIDs(h.getDeck(fresh(), base, 5000, "")); !has(ids, near) || !has(ids, mid) {
		t.Fatalf("5 km: %v", ids)
	}
	// with no radius parameter the buyer's saved setting applies (default 2000 m)
	saved := fresh()
	if ids := cardIDs(h.getDeck(saved, base, 0, "")); !has(ids, near) || has(ids, mid) {
		t.Fatalf("default 2 km: %v", ids)
	}
	h.wantStatus(h.do("PATCH", "/v1/users/me", saved, map[string]any{"radius_m": 10000}), 200, "set radius")
	if ids := cardIDs(h.getDeck(saved, base, 0, "later")); !has(ids, mid) {
		t.Fatalf("saved 10 km radius ignored: %v", ids)
	}
	for _, bad := range []int{400, 3000, 20000} {
		h.wantStatus(h.do("PATCH", "/v1/users/me", saved, map[string]any{"radius_m": bad}), 400, fmt.Sprint("radius_m ", bad))
	}
	h.wantStatus(h.do("GET", fmt.Sprintf("/v1/deck?lat=%v&lng=%v&radius=3000", base.lat, base.lng), saved, nil), 400, "unsupported radius")
}

func TestDeckRequiresAValidPosition(t *testing.T) {
	h := newHarness(t)
	_, buyer, _ := h.signup("Buyer")
	for _, q := range []string{"", "lat=1.2", "lng=36.8", "lat=91&lng=36", "lat=1&lng=181", "lat=abc&lng=36", "lat=0&lng=0", "lat=NaN&lng=36", "lat=1&lat=2&lng=3"} {
		h.wantStatus(h.do("GET", "/v1/deck?"+q, buyer, nil), 400, "query "+q)
	}
	h.wantStatus(h.do("GET", "/v1/deck?lat=1&lng=36", "", nil), 401, "anonymous")
}

func TestDeckIsAuditedCountedOnceAndCachedBriefly(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	a := h.publishedAt(h.sellerAt(base.north(200)), base.north(200), 530)
	b := h.publishedAt(h.sellerAt(base.north(400)), base.north(400), 531)
	_, buyer, _ := h.signup("Buyer")

	r1 := h.getDeck(buyer, base, 2000, "")
	deckID := r1.Body["deck_id"].(string)
	h.awaitCount(`SELECT count(*) FROM deck_audit WHERE deck_id = $1`, []any{deckID}, 2)
	for _, id := range []string{a, b} {
		for i := 0; i < 200 && h.impressions(id) != 1; i++ {
			time.Sleep(20 * time.Millisecond)
		}
		if h.impressions(id) != 1 {
			t.Fatalf("listing %s impressions = %d, want 1", id, h.impressions(id))
		}
	}
	var slotType string
	var score float64
	_ = h.st.DB.QueryRow(`SELECT slot_type, score FROM deck_audit WHERE deck_id = $1 ORDER BY position LIMIT 1`, deckID).Scan(&slotType, &score)
	if (slotType != "organic" && slotType != "global") || score <= 0 {
		t.Fatalf("audit row: %s %v", slotType, score)
	}

	// the same request a moment later is the same deck: no new impressions, no new audit
	r2 := h.getDeck(buyer, base, 2000, "")
	if r2.Header.Get("X-Cache") != "hit" || r2.Body["deck_id"] != deckID {
		t.Fatalf("cache: %q deck %v vs %v", r2.Header.Get("X-Cache"), r2.Body["deck_id"], deckID)
	}
	time.Sleep(200 * time.Millisecond)
	if h.impressions(a) != 1 || h.impressions(b) != 1 {
		t.Fatalf("a cached deck was counted again: %d %d", h.impressions(a), h.impressions(b))
	}
	// buyer privacy: the audit table has no place to put a position
	rows, _ := h.st.DB.Query(`SELECT column_name FROM information_schema.columns WHERE table_name = 'deck_audit'`)
	defer rows.Close()
	for rows.Next() {
		var c string
		_ = rows.Scan(&c)
		if strings.Contains(c, "lat") || strings.Contains(c, "lng") || strings.Contains(c, "loc") {
			t.Fatalf("deck_audit stores buyer position in column %q", c)
		}
	}
}

func TestServedCardsDoNotRepeatAndSwipedCardsLeave(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	var all []string
	for i := 0; i < 14; i++ { // more than one deck's worth
		p := base.north(float64(100 + i*60))
		all = append(all, h.publishedAt(h.sellerAt(p), p, 540+i))
	}
	phone, buyer, _ := h.signup("Buyer")
	d1 := cardIDs(h.getDeck(buyer, base, 2000, ""))
	// "served" must expire, or a buyer would never see a card again and the set would grow forever
	var buyerID string
	_ = h.st.DB.QueryRow(`SELECT id FROM users WHERE phone_e164 = $1`, phone).Scan(&buyerID)
	if ttl := h.srv.Redis.TTL(context.Background(), "served:"+buyerID).Val(); ttl <= 0 || ttl > time.Hour {
		t.Fatalf("served set TTL = %v, want within (0, 1h]", ttl)
	}
	d2 := cardIDs(h.getDeck(buyer, base, 2000, "next"))
	if len(d1) != 10 || len(d2) != 4 {
		t.Fatalf("14 listings should deal 10 then 4, got %d then %d", len(d1), len(d2))
	}
	for _, id := range d2 {
		if has(d1, id) {
			t.Fatalf("%s was dealt twice", id)
		}
	}
	if d3 := cardIDs(h.getDeck(buyer, base, 2000, "again")); len(d3) != 0 {
		t.Fatalf("deck is exhausted but dealt %v", d3)
	}
	_ = all
}

func TestSwipesAreRecordedOnceAndFeedTheInterestedList(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	sellerAccess := h.sellerAt(base.north(100))
	a := h.publishedAt(sellerAccess, base.north(100), 560)
	b := h.publishedAt(h.sellerAt(base.north(200)), base.north(200), 561)
	_, buyer, _ := h.signup("Buyer")
	swipe := func(id, action string) resp {
		return h.do("POST", "/v1/swipe", buyer, map[string]any{"listing_id": id, "action": action})
	}
	rightSwipes := func(id string) (n int) {
		_ = h.st.DB.QueryRow(`SELECT right_swipes FROM listings WHERE id = $1`, id).Scan(&n)
		return
	}
	action := func(id string) (a string) {
		_ = h.st.DB.QueryRow(`SELECT action FROM swipes WHERE listing_id = $1`, id).Scan(&a)
		return
	}

	h.wantStatus(swipe(a, "right"), 202, "right swipe")
	h.awaitCount(`SELECT right_swipes FROM listings WHERE id = $1`, []any{a}, 1)
	swipe(a, "right") // a retry, or a double tap
	swipe(a, "right")
	time.Sleep(300 * time.Millisecond)
	if rightSwipes(a) != 1 {
		t.Fatalf("right_swipes = %d after repeated swipes, want 1", rightSwipes(a))
	}
	h.wantStatus(swipe(b, "left"), 202, "left swipe")
	h.awaitCount(`SELECT count(*) FROM swipes WHERE listing_id = $1`, []any{b}, 1)

	// the interested list holds right swipes only
	got := h.do("GET", "/v1/me/interested", buyer, nil)
	h.wantStatus(got, 200, "interested")
	list := got.Body["listings"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != a {
		t.Fatalf("interested: %v", list)
	}
	if _, leak := list[0].(map[string]any)["base_price_cents"]; leak {
		t.Fatal("buyer's interested list leaks the base price")
	}

	// changing your mind replaces the action; up and down are accepted
	h.wantStatus(swipe(a, "left"), 202, "change of mind")
	for i := 0; i < 200 && action(a) != "left"; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if action(a) != "left" {
		t.Fatalf("action = %s", action(a))
	}
	if list := h.do("GET", "/v1/me/interested", buyer, nil).Body["listings"].([]any); len(list) != 0 {
		t.Fatalf("a left swipe must remove it from interested: %v", list)
	}
	h.wantStatus(swipe(a, "up"), 202, "up")
	h.wantStatus(swipe(a, "down"), 202, "down")

	// swiped listings never return to this buyer's deck
	if ids := cardIDs(h.getDeck(buyer, base, 2000, "after-swipes")); has(ids, a) || has(ids, b) {
		t.Fatalf("swiped cards came back: %v", ids)
	}

	// rejected requests
	h.wantStatus(swipe(a, "sideways"), 400, "bad action")
	h.wantStatus(swipe("nope", "right"), 400, "bad id")
	h.wantStatus(swipe("ffffffff-ffff-4fff-8fff-ffffffffffff", "right"), 404, "unknown listing")
	h.wantStatus(h.do("POST", "/v1/swipe", sellerAccess, map[string]any{"listing_id": a, "action": "right"}), 400, "own listing")
	h.wantStatus(h.do("POST", "/v1/swipe", buyer, `{"listing_id":"`+a+`","action":"right","admin":true}`), 400, "unknown field")
	h.wantStatus(h.do("POST", "/v1/swipe", "", map[string]any{"listing_id": a, "action": "right"}), 401, "anonymous")
}

func TestOnlyLiveListingsAreDealtOrSwipeable(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	s1, s2, s3, s4 := h.sellerAt(base.north(100)), h.sellerAt(base.north(150)), h.sellerAt(base.north(200)), h.sellerAt(base.north(250))
	live := h.publishedAt(s1, base.north(100), 570)
	sold := h.publishedAt(s2, base.north(150), 571)
	deleted := h.publishedAt(s3, base.north(200), 572)
	expired := h.publishedAt(s4, base.north(250), 573)
	h.wantStatus(h.do("POST", "/v1/listings/"+sold+"/sold", s2, nil), 200, "sold")
	h.wantStatus(h.do("DELETE", "/v1/listings/"+deleted, s3, nil), 204, "delete")
	if _, err := h.st.DB.Exec(`UPDATE listings SET expires_at = now() - interval '1 minute' WHERE id = $1`, expired); err != nil {
		t.Fatal(err)
	}
	h.awaitListing(deleted, "deleted")
	h.awaitListing(sold, "sold")

	_, buyer, _ := h.signup("Buyer")
	ids := cardIDs(h.getDeck(buyer, base, 2000, ""))
	if !has(ids, live) || has(ids, sold) || has(ids, deleted) || has(ids, expired) {
		t.Fatalf("only the live listing may be dealt: %v (live=%s)", ids, live)
	}
	for _, id := range []string{sold, deleted, expired} {
		h.wantStatus(h.do("POST", "/v1/swipe", buyer, map[string]any{"listing_id": id, "action": "right"}), 404, "swipe on unavailable listing")
	}
}

func TestSpatialIndexIsUsableForTheRadiusQuery(t *testing.T) {
	h := newHarness(t)
	var plan strings.Builder
	err := h.st.WithTx(context.Background(), store.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true}, func(ctx context.Context, tx *sql.Tx) error {
		_, _ = tx.Exec(`SET LOCAL enable_seqscan = off`)
		rows, err := tx.Query(`EXPLAIN SELECT id FROM listings WHERE ST_DWithin(location, ST_SetSRID(ST_MakePoint(36.8, -1.2), 4326)::GEOGRAPHY, 2000)`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			_ = rows.Scan(&line)
			plan.WriteString(line + "\n")
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "listings_location_gix") {
		t.Fatalf("the radius query cannot use the spatial index:\n%s", plan.String())
	}
}

// seedListings inserts n live listings around base, spread over 400 verified shops, and removes
// them when the test ends. The rows are placed directly in the database: this exercises the read
// path at volume, not the creation flow (which the other tests cover).
func (h *harness) seedListings(base place, n int) (marker string) {
	h.t.Helper()
	// An earlier scale test bulk-deleted its rows on the way out. Vacuum now, synchronously, so PostgreSQL's
	// autovacuum does not start in the middle of the measurement and starve it (it did, on a one-CPU machine).
	if _, err := h.st.DB.Exec(`VACUUM (ANALYZE) listings, sellers`); err != nil {
		h.t.Fatal(err)
	}
	marker = fmt.Sprintf("scale-%d", time.Now().UnixNano())
	_, err := h.st.DB.Exec(`
		INSERT INTO sellers (id, user_id, shop_name, lat, lng, location, status, created_at, updated_at)
		SELECT gen_random_uuid(), gen_random_uuid(), $3 || '-' || g, $1 + (random() - 0.5) * 0.18, $2 + (random() - 0.5) * 0.18,
		       NULL, 'verified', now(), now()
		FROM generate_series(1, 400) g`, base.lat, base.lng, marker)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		_, _ = h.st.DB.Exec(`DELETE FROM listings WHERE seller_id IN (SELECT id FROM sellers WHERE shop_name LIKE $1)`, marker+"-%")
		_, _ = h.st.DB.Exec(`DELETE FROM sellers WHERE shop_name LIKE $1`, marker+"-%")
	})
	// Each listing picks its own seller: squaring the random number skews the choice towards low
	// numbers, so a few shops are prolific and most have few, as in a real marketplace.
	_, err = h.st.DB.Exec(`
		WITH shops AS (SELECT id, lat, lng, row_number() OVER (ORDER BY id) AS rn FROM sellers WHERE shop_name LIKE $1),
		     picks AS (SELECT g, 1 + floor(power(random(), 2) * 400)::int AS rn FROM generate_series(1, $2) g)
		INSERT INTO listings (id, seller_id, title, description, category, subcategory, condition, base_price_cents, markup_percent,
		                      display_price_cents, lat, lng, status, created_at, updated_at, published_at, expires_at, impressions)
		SELECT gen_random_uuid(), s.id, 'Listing ' || p.g, 'A seeded listing for the scale test.', 'Electronics', 'TVs', 'used_good',
		       100000, 10, 110000, s.lat + (random() - 0.5) * 0.02, s.lng + (random() - 0.5) * 0.02, 'published',
		       now(), now(), now() - make_interval(secs => random() * 30 * 86400), now() + interval '20 days', (random() * 300)::int
		FROM picks p JOIN shops s ON s.rn = p.rn`, marker+"-%", n)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, table := range []string{"sellers", "listings"} {
		if _, err := h.st.DB.Exec(`UPDATE ` + table + ` SET location = ST_SetSRID(ST_MakePoint(lng, lat), 4326)::GEOGRAPHY WHERE location IS NULL`); err != nil {
			h.t.Fatal(err)
		}
	}
	// Repeated seed-and-delete cycles leave dead rows behind; vacuum and analyse so the measurement
	// reflects the query, not leftover bloat or stale statistics.
	if _, err := h.st.DB.Exec(`VACUUM (ANALYZE) listings`); err != nil {
		h.t.Fatal(err)
	}
	var seeded int
	_ = h.st.DB.QueryRow(`SELECT count(*) FROM listings l JOIN sellers s ON s.id = l.seller_id WHERE s.shop_name LIKE $1`, marker+"-%").Scan(&seeded)
	if seeded != n {
		h.t.Fatalf("seeded %d listings, want %d", seeded, n)
	}
	return marker
}

// Measures the deck end to end at volume. The numbers are logged (run with -v); the assertions are
// ceilings that catch an accidental full scan.
func TestDeckAtScale(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	h.seedListings(base, 20000)

	_, buyer, _ := h.signup("Buyer")
	// Latency budgets are enforced only in a normal run: the race detector multiplies the cost of
	// decoding thousands of rows by tens, which says nothing about the product. Under -race this
	// test still verifies the allocation rules; CI runs a separate budget pass without it.
	enforceBudgets := !raceEnabled
	timed := func(radius int, cursor string) (resp, time.Duration) {
		start := time.Now()
		r := h.getDeck(buyer, base, radius, cursor)
		return r, time.Since(start)
	}
	_, _ = timed(10000, "warm-up") // loads caches; not measured
	median := func(d []time.Duration) time.Duration {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d[len(d)/2]
	}
	for _, radius := range []int{2000, 10000} {
		// Shared machines are noisy: a round whose median is over budget is measured again, and the
		// test fails only if three rounds in a row are.
		var miss resp
		var missTime time.Duration
		for round := 0; round < 3; round++ {
			var misses []time.Duration
			for i := 0; i < 5; i++ { // each cursor is a different deck: a genuine cache miss
				r, d := timed(radius, fmt.Sprint("m", radius, "-", round, "-", i))
				h.wantStatus(r, 200, "deck at scale")
				if round == 0 && i == 0 {
					miss = r
				}
				misses = append(misses, d)
			}
			if missTime = median(misses); !enforceBudgets || missTime <= 400*time.Millisecond {
				break
			}
		}
		hit, hitTime := timed(radius, fmt.Sprint("m", radius, "-0-0"))
		if hit.Header.Get("X-Cache") != "hit" {
			t.Fatalf("repeating a request was not a cache hit")
		}
		n := len(cardIDs(miss))
		t.Logf("20,000 listings, radius %5d m: cache miss median %6.1f ms (of 5), cache hit %5.1f ms, %d cards", radius, float64(missTime.Microseconds())/1000, float64(hitTime.Microseconds())/1000, n)
		if n != 10 {
			t.Fatalf("a dense area must deal a full deck of 10, got %d", n)
		}
		if enforceBudgets && (missTime > 400*time.Millisecond || hitTime > 60*time.Millisecond) {
			t.Fatalf("too slow: median miss %v, hit %v", missTime, hitTime)
		}

		// the allocation rules, read back from the audit table
		deckID := miss.Body["deck_id"].(string)
		h.awaitCount(`SELECT count(*) FROM deck_audit WHERE deck_id = $1`, []any{deckID}, 10)
		var organic, global, news, worstSeller int
		_ = h.st.DB.QueryRow(`SELECT count(*) FILTER (WHERE slot_type = 'organic'), count(*) FILTER (WHERE slot_type = 'global'),
			count(*) FILTER (WHERE new_listing) FROM deck_audit WHERE deck_id = $1`, deckID).Scan(&organic, &global, &news)
		_ = h.st.DB.QueryRow(`SELECT COALESCE(max(c), 0) FROM (SELECT count(*) c FROM deck_audit WHERE deck_id = $1 AND slot_type = 'global' GROUP BY seller_id) x`, deckID).Scan(&worstSeller)
		if organic != 4 || global != 6 || worstSeller > 2 || news < 1 {
			t.Fatalf("allocation at scale: organic=%d global=%d new=%d maxPerSeller=%d", organic, global, news, worstSeller)
		}
	}
}

// A query with no exclusions must not silently return nothing (a nil Go slice is SQL NULL).
func TestDeckQueryWithoutExclusionsReturnsRows(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	id := h.publishedAt(h.sellerAt(base.north(100)), base.north(100), 580)
	_, buyer, _ := h.signup("Buyer")
	var buyerID string
	_ = h.st.DB.QueryRow(`SELECT id FROM users ORDER BY created_at DESC LIMIT 1`).Scan(&buyerID)
	_ = buyer
	rows, err := h.st.DeckCandidates(context.Background(), store.DeckQuery{Lat: base.lat, Lng: base.lng, RadiusM: 2000, BuyerID: buyerID, Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].ListingID != id {
		t.Fatalf("nil Exclude: %v %v", rows, err)
	}
}

// When indexed (scraped) vendors fill the nearest slots, organic slots must still be filled from the
// organic listings further out, and indexed listings must never occupy an organic slot.
func TestIndexedListingsNeverCrowdOutOrOccupyOrganicSlots(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	marker := h.seedListings(base, 3000)
	// the 400 nearest listings become indexed: they fill the whole nearest-200 global pool
	if _, err := h.st.DB.Exec(`UPDATE listings SET source = 'indexed' WHERE id IN (
		SELECT l.id FROM listings l JOIN sellers s ON s.id = l.seller_id WHERE s.shop_name LIKE $3
		ORDER BY ST_Distance(l.location, ST_SetSRID(ST_MakePoint($2, $1), 4326)::GEOGRAPHY) LIMIT 400)`, base.lat, base.lng, marker+"-%"); err != nil {
		t.Fatal(err)
	}
	_, buyer, _ := h.signup("Buyer")
	r := h.getDeck(buyer, base, 10000, "")
	h.wantStatus(r, 200, "deck")
	deckID := r.Body["deck_id"].(string)
	h.awaitCount(`SELECT count(*) FROM deck_audit WHERE deck_id = $1`, []any{deckID}, 10)

	var organicSlots, wrong int
	_ = h.st.DB.QueryRow(`SELECT count(*) FILTER (WHERE a.slot_type = 'organic'),
		count(*) FILTER (WHERE a.slot_type = 'organic' AND l.source <> 'organic')
		FROM deck_audit a JOIN listings l ON l.id = a.listing_id WHERE a.deck_id = $1`, deckID).Scan(&organicSlots, &wrong)
	if organicSlots != 4 || wrong != 0 {
		t.Fatalf("organic slots = %d (want 4), of which %d hold non-organic listings", organicSlots, wrong)
	}
}

// Already-served listings are filtered after the query, so the query must fetch enough extra rows
// for the page to still come back full.
func TestExcludedListingsDoNotShortenThePage(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	var ids []string
	for i := 0; i < 5; i++ {
		p := base.north(float64(100 + i*100))
		ids = append(ids, h.publishedAt(h.sellerAt(p), p, 590+i)) // nearest first
	}
	_, _, _ = h.signup("Buyer")
	var buyerID string
	_ = h.st.DB.QueryRow(`SELECT id FROM users ORDER BY created_at DESC LIMIT 1`).Scan(&buyerID)

	rows, err := h.st.DeckCandidates(context.Background(), store.DeckQuery{Lat: base.lat, Lng: base.lng, RadiusM: 2000, BuyerID: buyerID,
		Exclude: []string{ids[0], ids[1]}, Limit: 2})
	if err != nil || len(rows) != 2 || rows[0].ListingID != ids[2] || rows[1].ListingID != ids[3] {
		t.Fatalf("with the 2 nearest excluded and Limit 2, want the next 2 (%s, %s); got %d rows %v err %v", ids[2], ids[3], len(rows), rows, err)
	}
	// exclusions that match nothing in range must not let extra rows past the limit
	rows, _ = h.st.DeckCandidates(context.Background(), store.DeckQuery{Lat: base.lat, Lng: base.lng, RadiusM: 2000, BuyerID: buyerID,
		Exclude: []string{"ffffffff-ffff-4fff-8fff-fffffffffff1", "ffffffff-ffff-4fff-8fff-fffffffffff2", "ffffffff-ffff-4fff-8fff-fffffffffff3"}, Limit: 2})
	if len(rows) != 2 {
		t.Fatalf("Limit 2 returned %d rows", len(rows))
	}
	// no exclusions: the nearest, in order
	rows, _ = h.st.DeckCandidates(context.Background(), store.DeckQuery{Lat: base.lat, Lng: base.lng, RadiusM: 2000, BuyerID: buyerID, Limit: 3})
	if len(rows) != 3 || rows[0].ListingID != ids[0] || rows[2].ListingID != ids[2] {
		t.Fatalf("nearest first: %v", rows)
	}
}
