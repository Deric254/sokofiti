package materialize

import (
	"strings"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

const (
	wPayment = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	wSeller  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	wLock    = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
)

func subj(typ, id, kind, payload string) event.Event {
	e := ev(typ, payload)
	e.Subject = event.Subject{ID: id, Type: kind}
	return e
}

func initiated(overrides string) event.Event {
	base := `"payment_id":"` + wPayment + `","seller_id":"` + wSeller + `","purpose":"topup","amount_cents":50000,"msisdn":"254708374149","checkout_request_id":"ws_CO_1","merchant_request_id":"mr-1"`
	return subj("payment.initiated", wPayment, "payment", `{`+base+overrides+`}`)
}

func TestPaymentInitiatedRecordsAPendingPayment(t *testing.T) {
	stmts, err := Reduce(initiated(""))
	if err != nil || len(stmts) != 1 || !strings.Contains(stmts[0].SQL, "INSERT INTO payments") || !strings.Contains(stmts[0].SQL, "ON CONFLICT (id) DO NOTHING") {
		t.Fatalf("%v %+v", err, stmts)
	}
}

func TestPaymentInitiatedRejectsWhatCanNeverBeApplied(t *testing.T) {
	bad := map[string]event.Event{
		"zero amount":        initiated(`,"amount_cents":0`),
		"fractional amount":  initiated(`,"amount_cents":50050`),
		"over the limit":     initiated(`,"amount_cents":15000100`),
		"negative":           initiated(`,"amount_cents":-100`),
		"unknown purpose":    initiated(`,"purpose":"gift"`),
		"local msisdn":       initiated(`,"msisdn":"0708374149"`),
		"foreign msisdn":     initiated(`,"msisdn":"255708374149"`),
		"checkout id junk":   initiated(`,"checkout_request_id":"a b;drop"`),
		"empty checkout":     initiated(`,"checkout_request_id":""`),
		"seller not uuid":    initiated(`,"seller_id":"nope"`),
		"subject mismatch":   subj("payment.initiated", wSeller, "payment", `{"payment_id":"`+wPayment+`","seller_id":"`+wSeller+`","purpose":"topup","amount_cents":100,"msisdn":"254708374149","checkout_request_id":"x"}`),
		"subject wrong type": subj("payment.initiated", wPayment, "seller", `{"payment_id":"`+wPayment+`","seller_id":"`+wSeller+`","purpose":"topup","amount_cents":100,"msisdn":"254708374149","checkout_request_id":"x"}`),
	}
	for name, e := range bad {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		} else if _, ok := err.(*PayloadError); !ok {
			t.Errorf("%s: %T, want PayloadError", name, err)
		}
	}
}

func TestTopupCompletionCreditsTheWalletInTheSameTransactionAndOnlyOnce(t *testing.T) {
	e := subj("payment.completed", wPayment, "payment", `{"payment_id":"`+wPayment+`","purpose":"topup","trans_id":"RKTQDM7W6S"}`)
	stmts, err := Reduce(e)
	if err != nil || len(stmts) != 4 {
		t.Fatalf("%v, %d statements", err, len(stmts))
	}
	all := ""
	for _, s := range stmts {
		all += s.SQL + "\n"
	}
	for _, want := range []string{"status = 'completed'", "FOR UPDATE", "INSERT INTO wallet_ledger", "'topup'", "ON CONFLICT DO NOTHING", "sum(available_delta)"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	if !strings.Contains(stmts[2].SQL, "p.status = 'completed'") || !strings.Contains(stmts[2].SQL, "p.purpose = 'topup'") {
		t.Errorf("the credit must come from the payment row, not the event payload:\n%s", stmts[2].SQL)
	}
	if got := stmts[2].Args[1]; got != e.ID {
		t.Errorf("the ledger row must be keyed by the event id: %v", got)
	}
}

func TestActivationCompletionVerifiesAPendingShopAndNeverTouchesTheWallet(t *testing.T) {
	stmts, err := Reduce(subj("payment.completed", wPayment, "payment", `{"payment_id":"`+wPayment+`","purpose":"activation"}`))
	if err != nil || len(stmts) != 2 {
		t.Fatalf("%v, %d statements", err, len(stmts))
	}
	if !strings.Contains(stmts[1].SQL, "SET status = 'verified'") || !strings.Contains(stmts[1].SQL, "status = 'pending'") || strings.Contains(stmts[1].SQL, "wallet") {
		t.Fatalf("a suspended shop must stay suspended and the wallet untouched:\n%s", stmts[1].SQL)
	}
}

func TestPaymentCompletedValidation(t *testing.T) {
	for name, e := range map[string]event.Event{
		"bad receipt":      subj("payment.completed", wPayment, "payment", `{"payment_id":"`+wPayment+`","purpose":"topup","trans_id":"abc"}`),
		"lowercase":        subj("payment.completed", wPayment, "payment", `{"payment_id":"`+wPayment+`","purpose":"topup","trans_id":"rktqdm7w6s"}`),
		"unknown purpose":  subj("payment.completed", wPayment, "payment", `{"payment_id":"`+wPayment+`","purpose":"gift"}`),
		"subject mismatch": subj("payment.completed", wSeller, "payment", `{"payment_id":"`+wPayment+`","purpose":"topup"}`),
		"not a payment":    subj("payment.completed", wPayment, "seller", `{"payment_id":"`+wPayment+`","purpose":"topup"}`),
	} {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// reconciliation completes a payment without a receipt number
	if _, err := Reduce(subj("payment.completed", wPayment, "payment", `{"payment_id":"`+wPayment+`","purpose":"topup","via":"reconciliation"}`)); err != nil {
		t.Errorf("a completion without a receipt must be accepted: %v", err)
	}
}

func TestPaymentFailedOnlyAffectsAPendingPaymentAndBoundsTheReason(t *testing.T) {
	stmts, err := Reduce(subj("payment.failed", wPayment, "payment", `{"payment_id":"`+wPayment+`","reason":"`+strings.Repeat("x", 500)+`"}`))
	if err != nil || len(stmts) != 1 || !strings.Contains(stmts[0].SQL, "status = 'pending'") {
		t.Fatalf("%v %+v", err, stmts)
	}
	if got := stmts[0].Args[1].(string); len(got) != 200 {
		t.Fatalf("reason not bounded: %d", len(got))
	}
}

func TestUnmatchedPaymentsAreRecordedForAPersonToResolve(t *testing.T) {
	e := subj("payment.unmatched", wLock, "checkout", `{"checkout_request_id":"ws_CO_9","reason":"amount_mismatch","result_code":0,"trans_id":"RKTQDM7W6S","amount_cents":12300,"msisdn":"254708374149"}`)
	stmts, err := Reduce(e)
	if err != nil || len(stmts) != 1 || !strings.Contains(stmts[0].SQL, "INSERT INTO unmatched_payments") {
		t.Fatalf("%v %+v", err, stmts)
	}
	for name, bad := range map[string]string{
		"no reason":   `{"checkout_request_id":"ws_CO_9","reason":""}`,
		"bad id":      `{"checkout_request_id":"a b","reason":"x"}`,
		"huge msisdn": `{"checkout_request_id":"x","reason":"x","msisdn":"` + strings.Repeat("1", 40) + `"}`,
	} {
		if _, err := Reduce(subj("payment.unmatched", wLock, "checkout", bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestLockIsGuardedAgainstOverdraftAndDuplicates(t *testing.T) {
	stmts, err := Reduce(subj("wallet.lock", wSeller, "seller", `{"seller_id":"`+wSeller+`","amount_cents":2000,"ref":"lead-1"}`))
	if err != nil || len(stmts) != 4 {
		t.Fatalf("%v, %d statements", err, len(stmts))
	}
	if !strings.Contains(stmts[0].SQL, "FOR UPDATE") {
		t.Error("the seller row must be locked first so concurrent events serialise")
	}
	ledger := stmts[1].SQL
	for _, want := range []string{"s.wallet_balance_cents >= $3", "NOT ($5 <> '' AND EXISTS", "wallet_locks wl", "ON CONFLICT DO NOTHING"} {
		if !strings.Contains(ledger, want) {
			t.Errorf("ledger insert lacks %q:\n%s", want, ledger)
		}
	}
	if stmts[1].Args[2] != int64(2000) || stmts[1].Args[3] != int64(-2000) {
		t.Errorf("a lock moves spendable to locked: %v", stmts[1].Args)
	}
	if !strings.Contains(stmts[2].SQL, "WHERE EXISTS (SELECT 1 FROM wallet_ledger WHERE event_id = $2)") {
		t.Errorf("the lock row exists only if the ledger row was written:\n%s", stmts[2].SQL)
	}
	if !strings.Contains(stmts[3].SQL, "sum(available_delta)") || !strings.Contains(stmts[3].SQL, "sum(locked_delta)") {
		t.Errorf("balances come from the ledger:\n%s", stmts[3].SQL)
	}
}

func TestLockValidation(t *testing.T) {
	for name, e := range map[string]event.Event{
		"zero":         subj("wallet.lock", wSeller, "seller", `{"seller_id":"`+wSeller+`","amount_cents":0}`),
		"negative":     subj("wallet.lock", wSeller, "seller", `{"seller_id":"`+wSeller+`","amount_cents":-5}`),
		"huge":         subj("wallet.lock", wSeller, "seller", `{"seller_id":"`+wSeller+`","amount_cents":99999999999}`),
		"long ref":     subj("wallet.lock", wSeller, "seller", `{"seller_id":"`+wSeller+`","amount_cents":1,"ref":"`+strings.Repeat("r", 101)+`"}`),
		"subject":      subj("wallet.lock", wPayment, "seller", `{"seller_id":"`+wSeller+`","amount_cents":1}`),
		"subject type": subj("wallet.lock", wSeller, "user", `{"seller_id":"`+wSeller+`","amount_cents":1}`),
	} {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestCaptureAndReleaseSettleAHeldLockOnceAndTakeTheAmountFromTheLock(t *testing.T) {
	payload := `{"seller_id":"` + wSeller + `","lock_id":"` + wLock + `"}`
	cap, err := Reduce(subj("wallet.capture", wSeller, "seller", payload))
	if err != nil || len(cap) != 4 {
		t.Fatalf("%v %d", err, len(cap))
	}
	if !strings.Contains(cap[1].SQL, "'capture', 0, -wl.amount_cents") || !strings.Contains(cap[1].SQL, "wl.status = 'held'") {
		t.Errorf("capture removes the hold without returning it:\n%s", cap[1].SQL)
	}
	if !strings.Contains(cap[2].SQL, "SET status = 'captured'") || !strings.Contains(cap[2].SQL, "status = 'held'") {
		t.Errorf("a hold settles once:\n%s", cap[2].SQL)
	}
	rel, err := Reduce(subj("wallet.release", wSeller, "seller", payload))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rel[1].SQL, "'release', wl.amount_cents, -wl.amount_cents") || !strings.Contains(rel[2].SQL, "SET status = 'released'") {
		t.Errorf("release returns the hold to spendable:\n%s\n%s", rel[1].SQL, rel[2].SQL)
	}
	for name, e := range map[string]event.Event{
		"no lock": subj("wallet.capture", wSeller, "seller", `{"seller_id":"`+wSeller+`"}`),
		"subject": subj("wallet.release", wLock, "seller", payload),
	} {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestNothingWritesTheBalanceColumnsExceptTheRecompute(t *testing.T) {
	for _, e := range []event.Event{
		subj("payment.completed", wPayment, "payment", `{"payment_id":"`+wPayment+`","purpose":"topup"}`),
		subj("wallet.lock", wSeller, "seller", `{"seller_id":"`+wSeller+`","amount_cents":1}`),
		subj("wallet.capture", wSeller, "seller", `{"seller_id":"`+wSeller+`","lock_id":"`+wLock+`"}`),
		subj("wallet.release", wSeller, "seller", `{"seller_id":"`+wSeller+`","lock_id":"`+wLock+`"}`),
	} {
		stmts, err := Reduce(e)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stmts {
			if strings.Contains(s.SQL, "wallet_balance_cents =") && !strings.Contains(s.SQL, "sum(available_delta)") {
				t.Errorf("%s mutates the balance directly:\n%s", e.Type, s.SQL)
			}
		}
	}
}

func TestValidReceipt(t *testing.T) {
	for _, ok := range []string{"RKTQDM7W6S", "QGH1234567", "ABCDEFGH", "ABCDEFGHIJKL"} {
		if !ValidReceipt(ok) {
			t.Errorf("rejected %q", ok)
		}
	}
	for _, bad := range []string{"", "short", "lowercase12", "RKTQDM7W6S ", "RKTQ-DM7W6S", "ABCDEFGHIJKLM"} {
		if ValidReceipt(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}
