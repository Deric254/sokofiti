package acid_test

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

const shilling = 100

func TestParallelTopupsEqualTheSerialSum(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	const n = 24
	var want int64
	inits := make([]event.Event, n)
	comps := make([]event.Event, n)
	for i := 0; i < n; i++ {
		amount := int64(100+i) * shilling
		want += amount
		inits[i], comps[i], _ = r.payment(seller, amount)
	}
	var errs atomic.Int32
	parallel(n, func(i int) {
		if _, err := r.apply(inits[i]); err != nil {
			errs.Add(1)
			t.Errorf("initiate %d: %v", i, err)
			return
		}
		if _, err := r.apply(comps[i]); err != nil {
			errs.Add(1)
			t.Errorf("complete %d: %v", i, err)
		}
	})
	avail, locked := r.balances(seller)
	if avail != want || locked != 0 {
		t.Fatalf("balance %d/%d, the serial result is %d/0", avail, locked, want)
	}
	if got := r.q(`SELECT count(*) FROM wallet_ledger WHERE reason = 'topup'`); got != n {
		t.Fatalf("%d ledger entries, want %d", got, n)
	}
	r.invariantsHold()
}

// The same completion delivered many times at once (a Kafka redelivery storm), and the same payment
// re-announced under brand new event ids (a Safaricom callback retry), credit the wallet exactly once.
func TestDuplicateSafaricomCallbacksCreditOnce(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	init, comp, id := r.payment(seller, 500*shilling)
	r.must(init)

	var newly atomic.Int32
	parallel(16, func(int) {
		ok, err := r.apply(comp)
		if err != nil {
			t.Errorf("redelivery: %v", err)
		}
		if ok {
			newly.Add(1)
		}
	})
	if newly.Load() != 1 {
		t.Fatalf("%d deliveries reported themselves new, want exactly 1", newly.Load())
	}
	parallel(12, func(int) { // same payment, different event ids
		again := r.ev("payment.completed", "payment", id, map[string]any{"payment_id": id, "purpose": "topup", "trans_id": receiptOf(comp)})
		if _, err := r.apply(again); err != nil {
			t.Errorf("re-emitted completion: %v", err)
		}
	})
	if avail, _ := r.balances(seller); avail != 500*shilling {
		t.Fatalf("credited %d, want 50000 exactly once", avail)
	}
	if n := r.q(`SELECT count(*) FROM wallet_ledger WHERE reason = 'topup' AND ref = $1`, id); n != 1 {
		t.Fatalf("%d ledger entries for one payment", n)
	}
	r.invariantsHold()
}

func receiptOf(e event.Event) string {
	var p struct {
		TransID string `json:"trans_id"`
	}
	_ = jsonUnmarshal(e.Payload, &p)
	return p.TransID
}

// Twenty requests each try to hold 1000 shillings of a 5000 shilling wallet. Serially exactly five win.
func TestDoubleSpendOfLeadFeesNeverOverdraws(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	r.fund(seller, 5000*shilling)
	const n = 20
	locks := make([]event.Event, n)
	for i := range locks {
		locks[i] = r.lock(seller, 1000*shilling, "lead-"+event.NewUUID())
	}
	parallel(n, func(i int) {
		if _, err := r.apply(locks[i]); err != nil {
			t.Errorf("lock %d: %v (a refused hold must be a no-op, never an error)", i, err)
		}
	})
	avail, locked := r.balances(seller)
	if avail != 0 || locked != 5000*shilling {
		t.Fatalf("balance %d available, %d locked; serial result is 0 and 500000", avail, locked)
	}
	if held := r.q(`SELECT count(*) FROM wallet_locks WHERE status = 'held'`); held != 5 {
		t.Fatalf("%d holds, want 5", held)
	}
	r.invariantsHold()
}

// One lead, twelve simultaneous attempts (a double tap, a retry): one hold, one fee.
func TestOneLeadOneHoldUnderRace(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	r.fund(seller, 5000*shilling)
	locks := make([]event.Event, 12)
	for i := range locks {
		locks[i] = r.lock(seller, 1000*shilling, "the-one-lead")
	}
	parallel(len(locks), func(i int) {
		if _, err := r.apply(locks[i]); err != nil {
			t.Errorf("lock %d: %v", i, err)
		}
	})
	if n := r.q(`SELECT count(*) FROM wallet_locks WHERE ref = 'the-one-lead'`); n != 1 {
		t.Fatalf("%d holds for one lead", n)
	}
	if avail, locked := r.balances(seller); avail != 4000*shilling || locked != 1000*shilling {
		t.Fatalf("balance %d/%d, want 400000/100000", avail, locked)
	}
	r.invariantsHold()
}

// Capture and release race for one hold, many times over: it settles once, one way.
func TestCaptureAndReleaseRaceSettlesOnce(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	r.fund(seller, 5000*shilling)
	const n = 10
	lockIDs := make([]string, n)
	for i := 0; i < n; i++ {
		l := r.lock(seller, 100*shilling, "lead-"+event.NewUUID())
		r.must(l)
		lockIDs[i] = l.ID
	}
	parallel(2*n, func(i int) {
		kind := "capture"
		if i%2 == 1 {
			kind = "release"
		}
		e := r.ev("wallet."+kind, "seller", seller, map[string]any{"seller_id": seller, "lock_id": lockIDs[i/2]})
		if _, err := r.apply(e); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	})
	if settled := r.q(`SELECT count(*) FROM wallet_ledger WHERE reason IN ('capture', 'release')`); settled != n {
		t.Fatalf("%d settlement entries for %d holds", settled, n)
	}
	if _, locked := r.balances(seller); locked != 0 {
		t.Fatalf("%d still locked after every hold was settled", locked)
	}
	r.invariantsHold()
}

// Sixteen sign-ups race for one phone number: exactly one account exists, the rest are parked as
// permanent failures (never retried forever, never blocking), and nothing else is damaged.
func TestConcurrentSignupsForOnePhone(t *testing.T) {
	r := newRig(t)
	const n = 16
	evs := make([]event.Event, n)
	for i := range evs {
		evs[i] = r.ev("user.created", "user", event.NewUUID(), map[string]any{"phone": "+254791360805", "display_name": "Racer"})
	}
	var parked, applied atomic.Int32
	parallel(n, func(i int) {
		ok, err := r.apply(evs[i])
		var pe *materialize.PayloadError
		switch {
		case err == nil && ok:
			applied.Add(1)
		case errors.As(err, &pe):
			parked.Add(1)
		default:
			t.Errorf("signup %d: ok=%v err=%v", i, ok, err)
		}
	})
	if applied.Load() != 1 || parked.Load() != n-1 {
		t.Fatalf("applied %d, parked %d; want 1 and %d", applied.Load(), parked.Load(), n-1)
	}
	if users := r.q(`SELECT count(*) FROM users WHERE phone_e164 = '+254791360805'`); users != 1 {
		t.Fatalf("%d accounts for one phone", users)
	}
	r.invariantsHold()
}
