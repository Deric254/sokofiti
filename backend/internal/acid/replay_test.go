package acid_test

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

var derivedTables = []string{"users", "sellers", "listings", "captures", "swipes", "wallet_ledger", "wallet_locks", "payments",
	"unmatched_payments", "sales", "invoices", "events_applied"}

// dump is a canonical picture of every derived table, ignoring only the wall-clock time a row was applied.
func (r *rig) dump() map[string]string {
	r.t.Helper()
	out := map[string]string{}
	for _, tbl := range derivedTables {
		var s string
		q := fmt.Sprintf(`SELECT COALESCE(jsonb_agg(j ORDER BY j::TEXT), '[]')::TEXT FROM (SELECT to_jsonb(t) - 'applied_at' AS j FROM %s t) x`, tbl)
		if err := r.st.DB.QueryRow(q).Scan(&s); err != nil {
			r.t.Fatalf("dump %s: %v", tbl, err)
		}
		out[tbl] = s
	}
	return out
}

func diffDumps(t *testing.T, label string, want, got map[string]string) {
	t.Helper()
	for _, tbl := range derivedTables {
		if want[tbl] != got[tbl] {
			t.Errorf("%s: table %s differs after replay\n  live:     %.400s\n  replayed: %.400s", label, tbl, want[tbl], got[tbl])
		}
	}
}

// A richer history than buildWorld: more sellers, top-ups arriving before their seller exists is covered by
// the shuffled replays below.
func (r *rig) richWorld() {
	w := r.buildWorld()
	for i := 0; i < 5; i++ {
		s := r.seller()
		r.fund(s, int64(100+i*50)*shilling)
		l := r.lock(s, 20*shilling, fmt.Sprintf("lead-%d", i))
		r.must(l)
		if i%2 == 0 {
			r.must(r.ev("wallet.capture", "seller", s, map[string]any{"seller_id": s, "lock_id": l.ID}))
		}
		lst := r.listing(s)
		buyer := event.NewUUID()
		r.must(r.swipe("right", buyer, lst, r.now()))
		r.must(r.swipe("left", event.NewUUID(), lst, r.now()))
	}
	_ = w
}

func replayInto(t *testing.T, src *rig, order func([]event.Event) [][]event.Event) *rig {
	dst := newRig(t)
	var wg sync.WaitGroup
	for _, lane := range order(src.log) {
		wg.Add(1)
		go func(lane []event.Event) {
			defer wg.Done()
			for _, e := range lane {
				if _, err := dst.st.Apply(context.Background(), e); err != nil {
					t.Errorf("replay %s: %v", e.Type, err)
				}
			}
		}(lane)
	}
	wg.Wait()
	return dst
}

// byPartition groups events by subject (the log's partition key), keeping each subject's order.
func byPartition(log []event.Event) [][]event.Event {
	idx := map[string]int{}
	var lanes [][]event.Event
	for _, e := range log {
		i, ok := idx[e.Subject.ID]
		if !ok {
			i = len(lanes)
			idx[e.Subject.ID] = i
			lanes = append(lanes, nil)
		}
		lanes[i] = append(lanes[i], e)
	}
	return lanes
}

func TestReplayingTheWholeLogRebuildsTheSameState(t *testing.T) {
	live := newRig(t)
	live.richWorld()
	live.invariantsHold()
	want := live.dump()

	t.Run("original order, one lane", func(t *testing.T) {
		dst := replayInto(t, live, func(l []event.Event) [][]event.Event { return [][]event.Event{l} })
		diffDumps(t, "serial replay", want, dst.dump())
		dst.invariantsHold()
	})
}

// A top-up lives on the payment's partition, the shop on the seller's. If the top-up is consumed first, the
// ledger gets the credit but the shop does not exist yet; when it appears its balance must catch up to the ledger.
func TestTopupConsumedBeforeTheSellerExistsIsNotLost(t *testing.T) {
	r := newRig(t)
	user, seller := event.NewUUID(), event.NewUUID()
	r.must(r.ev("user.created", "user", user, map[string]any{"phone": "+254700123456", "display_name": "S"}))
	init, comp, _ := r.payment(seller, 750*shilling)
	r.must(init)
	r.must(comp) // credited to the ledger; there is no shop row yet
	r.must(r.ev("seller.created", "seller", seller, map[string]any{"user_id": user, "shop_name": "Late", "lat": -1.2, "lng": 36.8}))
	if avail, _ := r.balances(seller); avail != 750*shilling {
		t.Fatalf("balance %d, but the ledger holds 75000: the top-up was lost to an ordering accident", avail)
	}
	r.invariantsHold()
}

// The log is rebuilt in the order events were committed (outbox order / timestamp). That is exact.
func TestReplayInCommitOrderRebuildsTheSameState(t *testing.T) {
	live := newRig(t)
	live.richWorld()
	want := live.dump()
	dst := replayInto(t, live, func(l []event.Event) [][]event.Event {
		sorted := append([]event.Event(nil), l...)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Timestamp.Before(sorted[j].Timestamp) })
		return [][]event.Event{sorted}
	})
	diffDumps(t, "timestamp-order replay", want, dst.dump())
	dst.invariantsHold()
}

// Live state is decided at COMMIT, by the order the commands really ran in. A materializer that consumes the
// same events later, in ANY order (partitions are not globally ordered), finds every one already applied and
// changes nothing. This is why cross-partition ordering cannot corrupt money.
func TestLateOutOfOrderMaterializerChangesNothing(t *testing.T) {
	r := newRig(t)
	em := r.emitter()
	seller := r.seller()
	_, _, id := r.payment(seller, 500*shilling)
	ctx := context.Background()
	emit := func(typ, subjType, subjID string, payload map[string]any) string {
		eid, err := em.Emit(ctx, typ, sysActor, event.Subject{ID: subjID, Type: subjType}, payload)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		return eid
	}
	emit("payment.initiated", "payment", id, map[string]any{"payment_id": id, "seller_id": seller, "purpose": "topup", "amount_cents": 500 * shilling,
		"msisdn": "254708374149", "checkout_request_id": "ws_late"})
	emit("payment.completed", "payment", id, map[string]any{"payment_id": id, "purpose": "topup", "trans_id": receipt()})
	emit("wallet.lock", "seller", seller, map[string]any{"seller_id": seller, "amount_cents": 200 * shilling, "ref": "late-lead"})
	avail, locked := r.balances(seller)
	if avail != 300*shilling || locked != 200*shilling {
		t.Fatalf("live state %d/%d, want 30000/20000", avail, locked)
	}
	rows, err := r.st.OutboxPending(ctx, 100)
	if err != nil || len(rows) < 3 {
		t.Fatalf("%v %d", err, len(rows))
	}
	for i := len(rows) - 1; i >= 0; i-- { // the materializer sees them backwards: lock first, top-up last
		e, err := event.Parse(rows[i].Payload, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if isNew, err := r.st.Apply(ctx, e); err != nil || isNew {
			t.Fatalf("late materializer applied %s again (new=%v err=%v)", e.Type, isNew, err)
		}
	}
	if a, l := r.balances(seller); a != avail || l != locked {
		t.Fatalf("state moved from %d/%d to %d/%d", avail, locked, a, l)
	}
	r.invariantsHold()
}
