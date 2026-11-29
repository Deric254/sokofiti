package acid_test

import (
	"math/rand"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

func (r *rig) listing(seller string) string {
	r.t.Helper()
	id := event.NewUUID()
	r.must(r.ev("listing.created", "listing", id, map[string]any{
		"seller_id": seller, "title": "Samsung TV", "category": "electronics", "condition": "used_good",
		"base_price_cents": 1500000, "lat": -1.2186, "lng": 36.8856}))
	return id
}

func (r *rig) swipe(action, buyer, listing string, at time.Time) event.Event {
	return r.evAs("swipe."+action, buyer, "listing", listing, map[string]any{}, at)
}

// One buyer swiping right on one listing many times at once (a double tap, replayed taps) counts once; ten
// different buyers each tapping twice count ten. Serial result: right_swipes = 10.
func TestConcurrentRightSwipesCountOnce(t *testing.T) {
	r := newRig(t)
	listing := r.listing(r.seller())
	const buyers = 10
	var evs []event.Event
	for b := 0; b < buyers; b++ {
		buyer := event.NewUUID()
		for tap := 0; tap < 2; tap++ {
			evs = append(evs, r.swipe("right", buyer, listing, r.now()))
		}
	}
	parallel(len(evs), func(i int) {
		if _, err := r.apply(evs[i]); err != nil {
			t.Errorf("swipe %d: %v", i, err)
		}
	})
	if got := r.q(`SELECT right_swipes FROM listings WHERE id = $1`, listing); got != buyers {
		t.Fatalf("right_swipes = %d, serial result is %d", got, buyers)
	}
	if got := r.q(`SELECT count(*) FROM swipes WHERE listing_id = $1`, listing); got != buyers {
		t.Fatalf("%d swipe rows, want %d", got, buyers)
	}
	r.invariantsHold()
}

// Swipes by one buyer arrive in any order; the stored action is the one with the latest timestamp.
func TestConcurrentSwipesEndOnTheLatest(t *testing.T) {
	r := newRig(t)
	listing := r.listing(r.seller())
	buyer := event.NewUUID()
	base := time.Now().UTC().Add(-time.Minute)
	actions := []string{"left", "right", "up", "down", "left", "right", "down", "up"}
	evs := make([]event.Event, len(actions))
	for i, a := range actions {
		evs[i] = r.swipe(a, buyer, listing, base.Add(time.Duration(i)*time.Second))
	}
	rand.New(rand.NewSource(7)).Shuffle(len(evs), func(i, j int) { evs[i], evs[j] = evs[j], evs[i] })
	parallel(len(evs), func(i int) {
		if _, err := r.apply(evs[i]); err != nil {
			t.Errorf("swipe: %v", err)
		}
	})
	var action string
	if err := r.st.DB.QueryRow(`SELECT action FROM swipes WHERE buyer_id = $1 AND listing_id = $2`, buyer, listing).Scan(&action); err != nil {
		t.Fatal(err)
	}
	if action != actions[len(actions)-1] {
		t.Fatalf("final action %q, the latest swipe was %q", action, actions[len(actions)-1])
	}
}
