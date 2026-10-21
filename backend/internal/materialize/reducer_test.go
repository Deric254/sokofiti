package materialize

import (
	"encoding/json"
	"errors"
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
	for _, typ := range []string{"swipe.right", "search.executed", "deck.assembled", "payment.completed"} {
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
