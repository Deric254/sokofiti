package materialize

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

func ev(typ, payload string) event.Event {
	return event.Event{
		ID: "11111111-1111-4111-8111-111111111111", Type: typ,
		Subject:   event.Subject{ID: "33333333-3333-4333-8333-333333333333", Type: "x"},
		Payload:   json.RawMessage(payload),
		Timestamp: time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC),
	}
}

func TestDisplayPrice(t *testing.T) {
	cases := []struct {
		base   int64
		markup float64
		want   int64
	}{
		{3_500_000, 10, 3_850_000}, // KES 35,000 -> 38,500
		{1, 10, 1},                 // rounds half-up on tiny values
		{15, 10, 17},               // 1.5 -> 2 (half-up)
		{100_000, 5, 105_000},
		{100_000, 20, 120_000},
		{99_999_999_999, 20, 119_999_999_999}, // 119,999,999,998.8 rounds up
	}
	for _, c := range cases {
		if got := DisplayPrice(c.base, c.markup); got != c.want {
			t.Errorf("DisplayPrice(%d, %v) = %d, want %d", c.base, c.markup, got, c.want)
		}
	}
}

func TestReduceRejectsBadPayloads(t *testing.T) {
	good := `"seller_id":"44444444-4444-4444-8444-444444444444","title":"Samsung 55in TV","category":"Electronics",` +
		`"condition":"used_good","base_price_cents":3500000,"lat":-1.2,"lng":36.8`
	bad := []event.Event{
		ev("user.created", `{"phone":"0791360805"}`),
		ev("user.created", `not json`),
		ev("user.updated", `{"consumer_needs":"tv"}`),
		ev("seller.created", `{"user_id":"x","shop_name":"A","lat":1,"lng":1}`),
		ev("seller.created", `{"user_id":"44444444-4444-4444-8444-444444444444","shop_name":"A","lat":1,"lng":1,"radius_m":777}`),
		ev("listing.created", `{`+good+`,"markup_percent":50}`),
		ev("listing.created", `{`+good+`,"condition":"broken"}`),
		ev("listing.created", `{"seller_id":"44444444-4444-4444-8444-444444444444","title":"x","category":"c","condition":"new","base_price_cents":-5,"lat":1,"lng":1}`),
		ev("listing.updated", `{"base_price_cents":0}`),
	}
	for _, e := range bad {
		_, err := Reduce(e)
		var pe *PayloadError
		if !errors.As(err, &pe) {
			t.Errorf("%s %s: want PayloadError, got %v", e.Type, e.Payload, err)
		}
	}
}

func TestReduceIgnoresStatelessTypes(t *testing.T) {
	for _, typ := range []string{"intent.request_deal", "claim.page_viewed", "boost.purchased", "wallet.topup"} {
		if st, err := Reduce(ev(typ, `{}`)); err != nil || st != nil {
			t.Errorf("%s: got %v, %v", typ, st, err)
		}
	}
}

func TestListingLifecycleReducersRejectBadPayloads(t *testing.T) {
	const id = "44444444-4444-4444-8444-444444444444"
	bad := []event.Event{
		ev("listing.updated", `{"condition":"broken"}`),
		ev("listing.updated", `{"category":"  "}`),
		ev("listing.updated", `{"markup_percent":4.9}`),
		ev("listing.updated", `{"markup_percent":20.1}`),
		ev("listing.updated", `{"base_price_cents":-1}`),
		ev("listing.published", `{"public_image_key":"../../etc/passwd"}`),
		ev("listing.published", `{"public_image_key":"captures/x/y.jpg"}`),
		ev("listing.published", `{"expires_at":"tomorrow"}`),
		ev("listing.renewed", `{}`),
		ev("listing.renewed", `{"expires_at":"nope"}`),
		ev("listing.flagged", `{"reason":"because"}`),
		ev("listing.created", `{"seller_id":"`+id+`","title":"T","category":"c","condition":"new","base_price_cents":5,"lat":1,"lng":1,"capture_id":"nope"}`),
	}
	for _, e := range bad {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s %s accepted", e.Type, e.Payload)
		}
	}
	good := []event.Event{
		ev("listing.published", `{}`),
		ev("listing.published", `{"expires_at":"2026-11-18T09:00:00Z","public_image_key":"public/listings/`+id+`.jpg"}`),
		ev("listing.renewed", `{"expires_at":"2026-11-18T09:00:00Z"}`),
		ev("listing.flagged", `{}`),
		ev("listing.flagged", `{"reason":"category_mismatch"}`),
		ev("listing.deleted", `{}`),
		ev("listing.updated", `{"category":"Home","subcategory":"Furniture","markup_percent":15,"condition":"new"}`),
	}
	for _, e := range good {
		if st, err := Reduce(e); err != nil || len(st) != 1 {
			t.Errorf("%s %s: %v %d", e.Type, e.Payload, err, len(st))
		}
	}
}

func TestListingCreatedAttachesItsCapture(t *testing.T) {
	const id = "44444444-4444-4444-8444-444444444444"
	body := `{"seller_id":"` + id + `","title":"TV","category":"Electronics","condition":"new","base_price_cents":100,"lat":1,"lng":1`
	if st, _ := Reduce(ev("listing.created", body+`}`)); len(st) != 1 {
		t.Fatalf("a listing without a capture has nothing to attach: %d statements", len(st))
	}
	st, err := Reduce(ev("listing.created", body+`,"capture_id":"`+id+`"}`))
	if err != nil || len(st) != 2 || !strings.Contains(st[1].SQL, "'attached'") {
		t.Fatalf("%v %v", err, st)
	}
}

const (
	buyerID   = "55555555-5555-4555-8555-555555555555"
	listingID = "66666666-6666-4666-8666-666666666666"
	sellerUID = "77777777-7777-4777-8777-777777777777"
)

func slot(listing, seller, typ string) string {
	return `{"listing_id":"` + listing + `","seller_id":"` + seller + `","slot_type":"` + typ + `","score":0.5,"boost_applied":0,"new_listing":false}`
}

func uid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func TestSwipeReducerCountsRightSwipesOnlyOnce(t *testing.T) {
	mk := func(typ string) event.Event {
		e := ev(typ, `{}`)
		e.Actor = event.Actor{ID: buyerID, Role: "buyer"}
		e.Subject = event.Subject{ID: listingID, Type: "listing"}
		return e
	}
	right, err := Reduce(mk("swipe.right"))
	if err != nil || len(right) != 4 || !strings.Contains(right[0].SQL, "FOR UPDATE") || !strings.Contains(right[1].SQL, "NOT EXISTS") || !strings.Contains(right[1].SQL, "right_swipes + 1") {
		t.Fatalf("right swipe: %v %d", err, len(right))
	}
	for _, typ := range []string{"swipe.left", "swipe.up", "swipe.down"} {
		st, err := Reduce(mk(typ))
		if err != nil || len(st) != 3 || !strings.Contains(st[0].SQL, "FOR UPDATE") {
			t.Fatalf("%s: %v %d (only a right swipe touches the counter)", typ, err, len(st))
		}
		for _, s := range st {
			if strings.Contains(s.SQL, "right_swipes") {
				t.Fatalf("%s must not change right_swipes", typ)
			}
		}
	}
	bad := mk("swipe.right")
	bad.Actor.ID = "nope"
	if _, err := Reduce(bad); err == nil {
		t.Fatal("swipe by a non-uuid actor accepted")
	}
}

func TestDeckAssembledReducerValidation(t *testing.T) {
	mk := func(payload string) event.Event {
		e := ev("deck.assembled", payload)
		e.Actor = event.Actor{ID: buyerID, Role: "buyer"}
		e.Subject = event.Subject{ID: uid(1), Type: "deck"}
		return e
	}
	var ten, thirteen []string
	for i := 0; i < 13; i++ {
		s := slot(uid(100+i), sellerUID, "global")
		thirteen = append(thirteen, s)
		if i < 10 {
			ten = append(ten, s)
		}
	}
	st, err := Reduce(mk(`{"slots":[` + strings.Join(ten, ",") + `]}`))
	if err != nil || len(st) != 20 {
		t.Fatalf("a 10-card deck is one audit row and one impression per card: %v %d", err, len(st))
	}
	if !strings.Contains(st[0].SQL, "deck_audit") || !strings.Contains(st[1].SQL, "impressions + 1") {
		t.Fatalf("statements: %q / %q", st[0].SQL, st[1].SQL)
	}
	for name, payload := range map[string]string{
		"no slots":           `{"slots":[]}`,
		"missing slots":      `{}`,
		"too many slots":     `{"slots":[` + strings.Join(thirteen, ",") + `]}`,
		"duplicate card":     `{"slots":[` + slot(uid(5), sellerUID, "global") + `,` + slot(uid(5), sellerUID, "organic") + `]}`,
		"bad slot type":      `{"slots":[` + slot(uid(6), sellerUID, "sponsored") + `]}`,
		"bad listing id":     `{"slots":[` + slot("nope", sellerUID, "global") + `]}`,
		"bad seller id":      `{"slots":[` + slot(uid(7), "nope", "global") + `]}`,
		"score not a number": `{"slots":[{"listing_id":"` + uid(8) + `","seller_id":"` + sellerUID + `","slot_type":"global","score":"high"}]}`,
	} {
		if _, err := Reduce(mk(payload)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	e := mk(`{"slots":[` + slot(uid(9), sellerUID, "global") + `]}`)
	e.Actor.ID = "nope"
	if _, err := Reduce(e); err == nil {
		t.Error("deck by a non-uuid buyer accepted")
	}
}

func TestBuyerRadiusIsLimitedToTheAllowedChoices(t *testing.T) {
	for _, r := range []int{500, 1000, 2000, 5000, 10000} {
		if _, err := Reduce(ev("user.updated", fmt.Sprintf(`{"radius_m":%d}`, r))); err != nil {
			t.Errorf("%d rejected: %v", r, err)
		}
	}
	for _, r := range []int{0, 1, 499, 3000, 10001, -2000} {
		if _, err := Reduce(ev("user.updated", fmt.Sprintf(`{"radius_m":%d}`, r))); err == nil {
			t.Errorf("%d accepted", r)
		}
	}
}

func TestSearchExecutedReducer(t *testing.T) {
	mk := func(payload string) event.Event {
		e := ev("search.executed", payload)
		e.Actor = event.Actor{ID: buyerID, Role: "buyer"}
		e.Subject = event.Subject{ID: uid(1), Type: "search"}
		return e
	}
	good := `{"query":"samsung tv","parsed":{"category":"Electronics"},"result_count":4,"source":"vector","latency_ms":23,"cell":"-1.22,36.89"}`
	st, err := Reduce(mk(good))
	if err != nil || len(st) != 1 || !strings.Contains(st[0].SQL, "search_log") {
		t.Fatalf("%v %v", err, st)
	}
	for name, payload := range map[string]string{
		"empty query":          `{"query":"  ","result_count":0,"source":"none","latency_ms":1}`,
		"query too long":       `{"query":"` + strings.Repeat("a", 201) + `","result_count":0,"source":"none","latency_ms":1}`,
		"unknown source":       `{"query":"tv","result_count":0,"source":"magic","latency_ms":1}`,
		"negative count":       `{"query":"tv","result_count":-1,"source":"none","latency_ms":1}`,
		"negative latency":     `{"query":"tv","result_count":0,"source":"none","latency_ms":-5}`,
		"precise location":     `{"query":"tv","result_count":0,"source":"none","latency_ms":1,"cell":"-1.21861,36.88562"}`,
		"location injection":   `{"query":"tv","result_count":0,"source":"none","latency_ms":1,"cell":"1.00,2.00; DROP"}`,
		"parsed not an object": `{"query":"tv","result_count":0,"source":"none","latency_ms":1,"parsed":[1]}`,
	} {
		if _, err := Reduce(mk(payload)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	bad := mk(good)
	bad.Actor.ID = "nope"
	if _, err := Reduce(bad); err == nil {
		t.Error("search by a non-uuid user accepted")
	}
	if st, err := Reduce(mk(`{"query":"tv","result_count":0,"source":"none","latency_ms":0}`)); err != nil || len(st) != 1 {
		t.Errorf("a search without parsed attributes or a location is valid: %v", err)
	}
}

func TestDeletingAUserRemovesTheirBehaviouralTrail(t *testing.T) {
	st, err := Reduce(ev("user.deleted", `{}`))
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, s := range st {
		all.WriteString(s.SQL + "\n")
	}
	for _, want := range []string{"DELETE FROM search_log", "DELETE FROM swipes", "UPDATE deck_audit SET buyer_id = '00000000-0000-0000-0000-000000000000'", "DELETE FROM consents"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("account deletion does not run: %s", want)
		}
	}
}
