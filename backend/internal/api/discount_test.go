package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

func goodForm(listing string) map[string]any {
	return map[string]any{"listing_id": listing, "email": "  Amina.W@Example.co.ke ", "age_bracket": "25-34", "gender": "female",
		"consumer_needs": []string{"electronics", "Home", "Home"}, "consent": true}
}

func (h *harness) unlock(access string, body map[string]any) resp {
	h.t.Helper()
	return h.do("POST", "/v1/discount/unlock", access, body)
}

func (h *harness) discountOf(access, listing string) map[string]any {
	h.t.Helper()
	r := h.do("GET", "/v1/listings/"+listing, access, nil)
	h.wantStatus(r, 200, "get listing")
	d, _ := dig(r.Body, "listing", "discount").(map[string]any)
	return d
}

type profileRow struct {
	email, age, gender *string
	needs              string
}

func (h *harness) profile(userID string) (p profileRow) {
	h.t.Helper()
	if err := h.st.DB.QueryRow(`SELECT email, age_bracket, gender, consumer_needs::TEXT FROM users WHERE id = $1`, userID).
		Scan(&p.email, &p.age, &p.gender, &p.needs); err != nil {
		h.t.Fatal(err)
	}
	return
}

func (h *harness) unlockCount(userID string) (n int) {
	h.t.Helper()
	if err := h.st.DB.QueryRow(`SELECT count(*) FROM discount_unlocks WHERE user_id = $1`, userID).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return
}

func TestListingsAreLockedUntilTheBuyerUnlocksThem(t *testing.T) {
	h := newHarness(t)
	_, id := h.live(randomBase(), "Samsung television", nil)
	buyer := h.signupAccess()

	r := h.do("GET", "/v1/listings/"+id, buyer, nil)
	h.wantStatus(r, 200, "get")
	if dig(r.Body, "listing", "price_cents") != float64(3850000) {
		t.Fatalf("default price must be the display price: %v", r.Body)
	}
	d := h.discountOf(buyer, id)
	if d["unlocked"] != false || d["percent"] != float64(10) || d["member_price_cents"] != nil || d["saved_cents"] != nil {
		t.Fatalf("locked listing must show only the tag, nothing of the base price: %v", d)
	}
	if strings.Contains(fmt.Sprint(r.Body), "3500000") || strings.Contains(fmt.Sprint(r.Body), "base_price") {
		t.Fatalf("base price leaked from a locked listing: %v", r.Body)
	}
}

func TestUnlockingRecordsConsentAndProfileAndRevealsTheMemberPrice(t *testing.T) {
	h := newHarness(t)
	_, id := h.live(randomBase(), "Samsung television", nil)
	buyer := h.signupAccess()
	uid := h.userID(buyer)

	r := h.unlock(buyer, goodForm(id))
	h.wantStatus(r, 200, "unlock")
	d := r.Body["discount"].(map[string]any)
	if d["unlocked"] != true || d["listing_id"] != id || d["price_cents"] != float64(3850000) || d["member_price_cents"] != float64(3500000) ||
		d["saved_cents"] != float64(350000) || d["percent"] != float64(10) {
		t.Fatalf("discount: %v", d)
	}
	if got := h.discountOf(buyer, id); got["unlocked"] != true || got["member_price_cents"] != float64(3500000) {
		t.Fatalf("the detail page must now show the member price: %v", got)
	}

	p := h.profile(uid)
	if p.email == nil || *p.email != "amina.w@example.co.ke" || *p.age != "25-34" || *p.gender != "female" || p.needs != `["Electronics", "Home"]` {
		t.Fatalf("profile: %+v needs=%s", p, p.needs)
	}
	me := h.do("GET", "/v1/users/me", buyer, nil)
	if dig(me.Body, "user", "email") != "amina.w@example.co.ke" || dig(me.Body, "consents", "discount_unlock") != true {
		t.Fatalf("me: %v", me.Body)
	}
	var version, sig string
	var granted bool
	if err := h.st.DB.QueryRow(`SELECT version, signature, granted FROM consent_log WHERE user_id = $1 AND purpose = 'discount_unlock'`, uid).Scan(&version, &sig, &granted); err != nil {
		t.Fatal(err)
	}
	if version != "2026-10" || !granted || len(sig) < 40 {
		t.Fatalf("consent evidence: version=%q granted=%v signature=%q", version, granted, sig)
	}
	if h.unlockCount(uid) != 1 {
		t.Fatal("no unlock row")
	}
}

func TestOnceAMemberOneTapUnlocksAnyListing(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	seller, a := h.live(base, "Samsung television", nil)
	b := h.liveFor(seller, base, "Leather sofa", nil)
	buyer := h.signupAccess()
	uid := h.userID(buyer)
	h.wantStatus(h.unlock(buyer, goodForm(a)), 200, "first unlock")

	if d := h.discountOf(buyer, b); d["unlocked"] != false {
		t.Fatalf("membership must not unlock other listings by itself: %v", d)
	}
	r := h.unlock(buyer, map[string]any{"listing_id": b})
	h.wantStatus(r, 200, "one tap")
	if dig(r.Body, "discount", "unlocked") != true || dig(r.Body, "discount", "member_price_cents") != float64(3500000) {
		t.Fatalf("%v", r.Body)
	}
	h.wantStatus(h.unlock(buyer, map[string]any{"listing_id": b}), 200, "again")
	h.awaitCount(`SELECT count(*) FROM consent_log WHERE user_id = $1 AND purpose = 'discount_unlock'`, []any{uid}, 1)
	if h.unlockCount(uid) != 2 {
		t.Fatalf("want 2 unlocks, got %d", h.unlockCount(uid))
	}
}

func TestUnlockFormIsValidatedAndConsentIsRequired(t *testing.T) {
	h := newHarness(t)
	_, id := h.live(randomBase(), "Samsung television", nil)
	buyer := h.signupAccess()
	uid := h.userID(buyer)
	with := func(k string, v any) map[string]any { f := goodForm(id); f[k] = v; return f }
	without := func(k string) map[string]any { f := goodForm(id); delete(f, k); return f }
	for name, body := range map[string]map[string]any{
		"no consent":        without("consent"),
		"consent false":     with("consent", false),
		"no email":          without("email"),
		"bad email":         with("email", "not-an-email"),
		"display-name mail": with("email", "Amina <a@b.co>"),
		"no age":            without("age_bracket"),
		"bad age":           with("age_bracket", "17-24"),
		"bad gender":        with("gender", "other"),
		"unknown need":      with("consumer_needs", []string{"Weapons"}),
		"no listing":        without("listing_id"),
		"bad listing id":    with("listing_id", "nope"),
		"unknown field":     with("is_admin", true),
	} {
		h.wantStatus(h.unlock(buyer, body), 400, name)
	}
	if p := h.profile(uid); p.email != nil || p.age != nil || h.unlockCount(uid) != 0 {
		t.Fatalf("a rejected form must store nothing: %+v", p)
	}
	h.wantStatus(h.unlock(buyer, without("gender")), 200, "gender is optional")
	if p := h.profile(uid); p.gender != nil {
		t.Fatalf("unsent gender must stay empty: %v", *p.gender)
	}
}

func TestUnlockPreconditions(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	seller, id := h.live(base, "Samsung television", nil)
	draft := h.draftAt(seller, base)
	buyer := h.signupAccess()
	h.wantStatus(h.unlock(seller, goodForm(id)), 400, "own listing")
	h.wantStatus(h.unlock(buyer, goodForm(draft)), 404, "draft")
	h.wantStatus(h.unlock(buyer, goodForm(event.NewUUID())), 404, "unknown listing")
	h.wantStatus(h.unlock("", goodForm(id)), 401, "anonymous")
}

func TestUnlockIsRateLimited(t *testing.T) {
	h := newHarness(t)
	_, id := h.live(randomBase(), "Samsung television", nil)
	buyer := h.signupAccess()
	h.wantStatus(h.unlock(buyer, goodForm(id)), 200, "unlock")
	for i := 1; i < 30; i++ {
		h.wantStatus(h.unlock(buyer, map[string]any{"listing_id": id}), 200, fmt.Sprintf("request %d", i+1))
	}
	r := h.unlock(buyer, map[string]any{"listing_id": id})
	h.wantStatus(r, 429, "31st")
	if r.Header.Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
}

func TestMemberCanReplaceTheirProfile(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	seller, a := h.live(base, "Samsung television", nil)
	b := h.liveFor(seller, base, "Leather sofa", nil)
	buyer := h.signupAccess()
	h.wantStatus(h.unlock(buyer, goodForm(a)), 200, "first")
	f := goodForm(b)
	f["email"], f["age_bracket"] = "new@example.com", "45-54"
	delete(f, "consent") // already granted
	delete(f, "gender")
	h.wantStatus(h.unlock(buyer, f), 200, "second with a new profile")
	if p := h.profile(h.userID(buyer)); *p.email != "new@example.com" || *p.age != "45-54" || p.gender != nil {
		t.Fatalf("profile not replaced: %+v", p)
	}
	h.wantStatus(h.unlock(buyer, map[string]any{"listing_id": b, "consent": false}), 200, "already unlocked answers before the form is looked at")
	c := h.liveFor(seller, base, "Table", nil)
	h.wantStatus(h.unlock(buyer, map[string]any{"listing_id": c, "consent": false}), 400, "withdrawing is not done here")
	h.wantStatus(h.unlock(buyer, map[string]any{"listing_id": c, "email": "x@y.co"}), 400, "a profile needs an age bracket too")
}

func TestDiscountConsentCannotBeGrantedWithoutTheGate(t *testing.T) {
	h := newHarness(t)
	buyer := h.signupAccess()
	h.wantStatus(h.do("POST", "/v1/users/me/consent", buyer, map[string]any{"purpose": "discount_unlock", "granted": true}), 400, "grant outside the gate")
	h.wantStatus(h.do("POST", "/v1/users/me/consent", buyer, map[string]any{"purpose": "discount_unlock", "granted": false}), 200, "withdrawing is always allowed")
}

func TestRevokingConsentErasesTheDataAndRelocksEverything(t *testing.T) {
	h := newHarness(t)
	base := randomBase()
	seller, a := h.live(base, "Samsung television", nil)
	b := h.liveFor(seller, base, "Leather sofa", nil)
	buyer := h.signupAccess()
	uid := h.userID(buyer)
	h.wantStatus(h.unlock(buyer, goodForm(a)), 200, "unlock a")
	h.wantStatus(h.unlock(buyer, map[string]any{"listing_id": b}), 200, "unlock b")

	h.wantStatus(h.do("POST", "/v1/users/me/consent", buyer, map[string]any{"purpose": "discount_unlock", "granted": false}), 200, "revoke")
	h.awaitCount(`SELECT count(*) FROM discount_unlocks WHERE user_id = $1`, []any{uid}, 0)
	if p := h.profile(uid); p.email != nil || p.age != nil || p.gender != nil || p.needs != "[]" {
		t.Fatalf("the data the gate collected must be erased: %+v needs=%s", p, p.needs)
	}
	for _, id := range []string{a, b} {
		if d := h.discountOf(buyer, id); d["unlocked"] != false || d["member_price_cents"] != nil {
			t.Fatalf("listing %s still unlocked after revocation: %v", id, d)
		}
	}
	// the audit trail keeps both decisions
	h.awaitCount(`SELECT count(*) FROM consent_log WHERE user_id = $1 AND purpose = 'discount_unlock'`, []any{uid}, 2)
	// and unlocking again needs the form and a fresh consent
	h.wantStatus(h.unlock(buyer, map[string]any{"listing_id": a}), 400, "tap without the form")
	h.wantStatus(h.unlock(buyer, goodForm(a)), 200, "re-consent")
	if h.discountOf(buyer, a)["unlocked"] != true {
		t.Fatal("re-consent must unlock again")
	}
}

// Consent is enforced where the data is written, not only in the handler: an unlock event that
// arrives without consent (a bug, a replay, a forged producer) changes nothing.
func TestTheDatabaseRefusesDiscountDataWithoutConsent(t *testing.T) {
	h := newHarness(t)
	_, id := h.live(randomBase(), "Samsung television", nil)
	buyer := h.signupAccess()
	uid := h.userID(buyer)
	payload := map[string]any{"listing_id": id, "base_price_cents": 3500000, "display_price_cents": 3850000, "saved_cents": 350000,
		"profile": map[string]any{"email": "sneaky@example.com", "age_bracket": "25-34"}}
	emit := func() {
		t.Helper()
		eid, err := h.srv.Emitter.Emit(context.Background(), "discount.unlocked", event.Actor{ID: uid, Role: "buyer"}, event.Subject{ID: uid, Type: "user"}, payload)
		if err != nil {
			t.Fatal(err)
		}
		if !h.st.WaitApplied(context.Background(), eid, 5*time.Second) {
			t.Fatal("event not applied")
		}
	}
	emit() // never consented
	if p := h.profile(uid); p.email != nil || h.unlockCount(uid) != 0 {
		t.Fatalf("data stored without consent: %+v unlocks=%d", p, h.unlockCount(uid))
	}

	h.wantStatus(h.unlock(buyer, goodForm(id)), 200, "consent through the gate")
	h.wantStatus(h.do("POST", "/v1/users/me/consent", buyer, map[string]any{"purpose": "discount_unlock", "granted": false}), 200, "withdraw")
	h.awaitCount(`SELECT count(*) FROM discount_unlocks WHERE user_id = $1`, []any{uid}, 0)
	emit() // a late or replayed unlock after the withdrawal
	if p := h.profile(uid); p.email != nil || h.unlockCount(uid) != 0 {
		t.Fatalf("a replay resurrected withdrawn data: %+v unlocks=%d", p, h.unlockCount(uid))
	}
}

func TestDeletingTheAccountErasesTheGateData(t *testing.T) {
	h := newHarness(t)
	_, id := h.live(randomBase(), "Samsung television", nil)
	buyer := h.signupAccess()
	uid := h.userID(buyer)
	h.wantStatus(h.unlock(buyer, goodForm(id)), 200, "unlock")
	h.wantStatus(h.do("DELETE", "/v1/users/me", buyer, nil), 204, "delete")
	h.awaitCount(`SELECT count(*) FROM discount_unlocks WHERE user_id = $1`, []any{uid}, 0)
	if p := h.profile(uid); p.email != nil || p.age != nil || p.gender != nil {
		t.Fatalf("profile survived deletion: %+v", p)
	}
}

func TestMemberPriceShowsEverywhereTheBuyerSeesAListingAndNeverFromACache(t *testing.T) {
	h := newHarness(t)
	h.withSearch(`{}`)
	base := randomBase()
	_, id := h.live(base, "Samsung television", axis(0, 0))
	buyer := h.signupAccess()
	tag := func(cards any) map[string]any {
		for _, c := range cards.([]any) {
			if m := c.(map[string]any); m["id"] == id {
				d, _ := m["discount"].(map[string]any)
				return d
			}
		}
		t.Fatalf("listing %s not in %v", id, cards)
		return nil
	}
	deck := func() (map[string]any, string) {
		r := h.getDeck(buyer, base, 2000, "")
		h.wantStatus(r, 200, "deck")
		return tag(r.Body["cards"]), r.Header.Get("X-Cache")
	}

	if d, _ := deck(); d["unlocked"] != false || d["percent"] != float64(10) || d["member_price_cents"] != nil {
		t.Fatalf("deck card before unlocking: %v", d)
	}
	h.wantStatus(h.unlock(buyer, goodForm(id)), 200, "unlock")
	if d, cache := deck(); cache != "hit" || d["unlocked"] != true || d["member_price_cents"] != float64(3500000) {
		t.Fatalf("a cached deck must still show the buyer's unlock: cache=%q %v", cache, d)
	}
	if d := tag(h.searchAt(buyer, base, "television "+uniq(), 0).Body["results"]); d["unlocked"] != true || d["saved_cents"] != float64(350000) {
		t.Fatalf("search card: %v", d)
	}
	h.wantStatus(h.do("POST", "/v1/swipe", buyer, map[string]any{"listing_id": id, "action": "right"}), 202, "save")
	h.awaitCount(`SELECT count(*) FROM swipes WHERE buyer_id = $1`, []any{h.userID(buyer)}, 1)
	if d := tag(h.do("GET", "/v1/me/interested", buyer, nil).Body["listings"]); d["unlocked"] != true {
		t.Fatalf("saved list: %v", d)
	}

	// Revoking takes effect on the very next response, even from the cached deck.
	h.wantStatus(h.do("POST", "/v1/users/me/consent", buyer, map[string]any{"purpose": "discount_unlock", "granted": false}), 200, "revoke")
	if d, cache := deck(); cache != "hit" || d["unlocked"] != false || d["member_price_cents"] != nil {
		t.Fatalf("a cached deck showed a withdrawn unlock: cache=%q %v", cache, d)
	}
	if d := tag(h.searchAt(buyer, base, "television "+uniq(), 0).Body["results"]); d["unlocked"] != false || d["member_price_cents"] != nil {
		t.Fatalf("search card after revocation: %v", d)
	}
}

func TestOneBuyersUnlockNeverShowsToAnother(t *testing.T) {
	h := newHarness(t)
	_, id := h.live(randomBase(), "Samsung television", nil)
	a, b := h.signupAccess(), h.signupAccess()
	h.wantStatus(h.unlock(a, goodForm(id)), 200, "a unlocks")
	if d := h.discountOf(b, id); d["unlocked"] != false || d["member_price_cents"] != nil {
		t.Fatalf("buyer b sees buyer a's unlock: %v", d)
	}
}

func TestSellersNeverSeeTheDiscountMachinery(t *testing.T) {
	h := newHarness(t)
	seller, id := h.live(randomBase(), "Samsung television", nil)
	h.wantStatus(h.unlock(h.signupAccess(), goodForm(id)), 200, "a buyer unlocks")
	r := h.do("GET", "/v1/listings/"+id, seller, nil)
	h.wantStatus(r, 200, "seller view")
	body := fmt.Sprint(r.Body)
	if dig(r.Body, "listing", "base_price_cents") != float64(3500000) || strings.Contains(body, "discount") || strings.Contains(body, "3850000") {
		t.Fatalf("the seller sees their base price only: %v", r.Body)
	}
}
