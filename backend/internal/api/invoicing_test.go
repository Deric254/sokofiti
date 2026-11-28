package api_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/etims"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/invoicing"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// fakeSigner stands in for the eTIMS integrator.
type fakeSigner struct {
	mu      sync.Mutex
	signs   []etims.SignRequest
	lookups []string
	sign    func(n int, r etims.SignRequest) (etims.Signed, error)
	lookup  func(no string) (etims.Signed, error)
}

func (f *fakeSigner) Sign(_ context.Context, r etims.SignRequest) (etims.Signed, error) {
	f.mu.Lock()
	f.signs = append(f.signs, r)
	n, fn := len(f.signs), f.sign
	f.mu.Unlock()
	if fn != nil {
		return fn(n, r)
	}
	return etims.Signed{InvoiceNo: fmt.Sprint("K", n), ReceiptSignature: fmt.Sprint("SIG", n), QRURL: fmt.Sprint("https://qr.example/", n)}, nil
}

func (f *fakeSigner) Lookup(_ context.Context, no string) (etims.Signed, error) {
	f.mu.Lock()
	f.lookups = append(f.lookups, no)
	fn := f.lookup
	f.mu.Unlock()
	if fn != nil {
		return fn(no)
	}
	return etims.Signed{}, &etims.Error{Kind: etims.Request, Status: 404, Message: "not found"}
}

func (f *fakeSigner) calls() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.signs) }

func failWith(kind etims.Kind) *etims.Error {
	return &etims.Error{Kind: kind, Status: 500, Message: kind.String()}
}

var eatZone = time.FixedZone("EAT", 3*3600)

// scoped limits the job to the given shops: the test database also holds invoices queued by other tests,
// and the real job rightly sends every one that is due.
type scoped struct {
	*store.Store
	sellers map[string]bool
}

func (s scoped) keep(in []store.InvoiceJob, err error) ([]store.InvoiceJob, error) {
	var out []store.InvoiceJob
	for _, j := range in {
		if s.sellers[j.SellerID] {
			out = append(out, j)
		}
	}
	return out, err
}

func (s scoped) DueInvoices(ctx context.Context, now time.Time, _ int) ([]store.InvoiceJob, error) {
	return s.keep(s.Store.DueInvoices(ctx, now, 100000))
}

func (s scoped) UncertainInvoices(ctx context.Context, before time.Time, _ int) ([]store.InvoiceJob, error) {
	return s.keep(s.Store.UncertainInvoices(ctx, before, 100000))
}

func (s scoped) StuckSending(ctx context.Context, before time.Time, _ int) ([]store.InvoiceJob, error) {
	return s.keep(s.Store.StuckSending(ctx, before, 100000))
}

func (h *harness) invoicing(f *fakeSigner, shops ...shop) *invoicing.Service {
	ids := map[string]bool{}
	for _, s := range shops {
		ids[s.id] = true
	}
	return &invoicing.Service{State: scoped{h.st, ids}, Signer: f, Emitter: h.srv.Emitter, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: time.Now, TaxRate: 16,
		Claim:   func(context.Context, string, time.Duration) (bool, error) { return true, nil },
		Backoff: []time.Duration{-time.Second, -time.Second}} // retries are due at once
}

func (h *harness) flush(j *invoicing.Service) invoicing.Result {
	h.t.Helper()
	res, err := j.Flush(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return res
}

// owed makes a customer pay the shop for an item and returns the id of the queued invoice.
func (h *harness) owed(s shop, code string) string {
	h.t.Helper()
	_, trans := h.c2b(s.till, code, "34500.00")
	sale := h.sale(trans)
	if sale.invoice == nil {
		h.t.Fatalf("no invoice was queued: %+v", sale)
	}
	return *sale.invoice
}

type invoiceRow struct {
	status, error  string
	trader, number *string
	attempts       int
	resent         bool
}

func (h *harness) invoiceRow(id string) (r invoiceRow) {
	h.t.Helper()
	if err := h.st.DB.QueryRow(`SELECT status, last_error, trader_invoice_no, invoice_no, attempts, resent FROM invoices WHERE id = $1`, id).
		Scan(&r.status, &r.error, &r.trader, &r.number, &r.attempts, &r.resent); err != nil {
		h.t.Fatal(err)
	}
	return
}

func (h *harness) awaitInvoice(id, status string) invoiceRow {
	h.t.Helper()
	h.awaitCount(`SELECT count(*) FROM invoices WHERE id = $1 AND status = $2`, []any{id, status}, 1)
	return h.invoiceRow(id)
}

func TestAnInvoiceIsSignedAndStoredAndRecordedBeforeItIsSent(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "Samsung TV 43 inch", 3, "TV001")
	inv := h.owed(s, "TV001")

	f := &fakeSigner{}
	f.sign = func(n int, r etims.SignRequest) (etims.Signed, error) {
		// the attempt, and the number it took, must already be on record while the call is in flight
		var status string
		var attempts int
		if err := h.st.DB.QueryRow(`SELECT status, attempts FROM invoices WHERE id = $1 AND trader_invoice_no = $2`, inv, r.TraderInvoiceNo).Scan(&status, &attempts); err != nil || status != "sending" || attempts != 1 {
			t.Errorf("the attempt must be recorded before anything is sent: %q %d %v", status, attempts, err)
		}
		return etims.Signed{InvoiceNo: "9001", ReceiptSignature: "JVPGPLYGDJRSMXF2", QRURL: "https://etims.example/qr/9001", InternalData: "2ASOSC"}, nil
	}
	if res := h.flush(h.invoicing(f, s)); res.Signed != 1 {
		t.Fatalf("%+v", res)
	}
	row := h.awaitInvoice(inv, "generated")
	year := time.Now().In(eatZone).Year()
	if *row.trader != fmt.Sprintf("INV/%d/0001", year) || *row.number != "9001" || row.attempts != 1 || row.error != "" {
		t.Fatalf("%+v", row)
	}
	r := f.signs[0]
	line := r.Lines[0]
	if r.SellerPIN != goodPin || r.PaymentType != "MOBILE_MONEY" || r.TraderInvoiceNo != *row.trader || len(r.Lines) != 1 ||
		line.ItemName != "Samsung TV 43 inch" || line.Quantity != 1 || line.UnitPrice != 34500 || line.TaxRate != 16 || line.ItemCode == "" || r.ConfirmedAt.IsZero() {
		t.Fatalf("%+v", r)
	}
	got := h.do("GET", "/v1/invoices/"+inv, s.access, nil)
	if dig(got.Body, "invoice", "status") != "generated" || dig(got.Body, "invoice", "invoice_no") != "9001" ||
		dig(got.Body, "invoice", "receipt_signature") != "JVPGPLYGDJRSMXF2" || dig(got.Body, "invoice", "qr_url") != "https://etims.example/qr/9001" {
		t.Fatalf("the shop must see the signed receipt: %v", got.Body)
	}
	// a second pass signs nothing again
	h.flush(h.invoicing(f, s))
	if f.calls() != 1 {
		t.Fatalf("a signed invoice was sent again: %d calls", f.calls())
	}
}

func TestSignedInvoiceNumbersHaveNoGaps(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 10, "TV001")
	f := &fakeSigner{}
	f.sign = func(n int, r etims.SignRequest) (etims.Signed, error) {
		switch n {
		case 1:
			return etims.Signed{}, failWith(etims.ConnectionFailed) // A: never reached the integrator
		case 3:
			return etims.Signed{}, failWith(etims.InvalidData) // B: rejected for its data
		}
		return etims.Signed{InvoiceNo: fmt.Sprint("K", n), ReceiptSignature: "S"}, nil
	}
	jobs := h.invoicing(f, s)
	year := time.Now().In(eatZone).Year()

	a := h.owed(s, "TV001")
	h.flush(jobs)
	if row := h.awaitInvoice(a, "pending"); row.trader != nil || row.attempts != 1 {
		t.Fatalf("an unreachable integrator never saw the invoice, so its number goes back: %+v", row)
	}
	b := h.owed(s, "TV001")
	h.flush(jobs) // A succeeds with the number it had given back; B fails and gives its own back
	rowA := h.awaitInvoice(a, "generated")
	rowB := h.awaitInvoice(b, "failed")
	if *rowA.trader != fmt.Sprintf("INV/%d/0001", year) || rowB.trader != nil {
		t.Fatalf("A %+v B %+v", rowA, rowB)
	}
	c := h.owed(s, "TV001")
	h.flush(jobs)
	rowC := h.awaitInvoice(c, "generated")
	if *rowC.trader != fmt.Sprintf("INV/%d/0002", year) {
		t.Fatalf("a failed invoice must not use up a number: %+v", rowC)
	}
}

func TestAnUnreachableIntegratorIsRetriedThreeTimesWithBackoff(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	inv := h.owed(s, "TV001")
	f := &fakeSigner{sign: func(int, etims.SignRequest) (etims.Signed, error) {
		return etims.Signed{}, failWith(etims.ConnectionFailed)
	}}

	// with the real backoff, a deferred invoice is not due again straight away
	slow := h.invoicing(f, s)
	slow.Backoff = nil
	h.flush(slow)
	h.awaitInvoice(inv, "pending")
	h.flush(slow)
	if f.calls() != 1 {
		t.Fatalf("backoff not honoured: %d calls", f.calls())
	}
	var next time.Time
	if err := h.st.DB.QueryRow(`SELECT next_attempt_at FROM invoices WHERE id = $1`, inv).Scan(&next); err != nil || next.Before(time.Now().Add(30*time.Second)) {
		t.Fatalf("next attempt %v: the first retry waits about a minute", next)
	}

	if _, err := h.st.DB.Exec(`UPDATE invoices SET next_attempt_at = now() - INTERVAL '1 second' WHERE id = $1`, inv); err != nil {
		t.Fatal(err)
	}
	fast := h.invoicing(f, s)
	h.flush(fast) // its time has come: second attempt
	h.awaitCount(`SELECT count(*) FROM invoices WHERE id = $1 AND attempts = 2 AND status = 'pending'`, []any{inv}, 1)
	h.flush(fast) // third and last
	row := h.awaitInvoice(inv, "failed")
	if f.calls() != 3 || row.attempts != 3 || row.trader != nil || row.error == "" {
		t.Fatalf("%d calls %+v", f.calls(), row)
	}
	h.flush(fast)
	if f.calls() != 3 {
		t.Fatal("a failed invoice must not be retried automatically")
	}
}

func TestAnInvoiceInDoubtKeepsItsNumberAndIsResentOnceUnchanged(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	inv := h.owed(s, "TV001")
	f := &fakeSigner{sign: func(int, etims.SignRequest) (etims.Signed, error) {
		return etims.Signed{}, failWith(etims.ResponseTimeout)
	}}
	jobs := h.invoicing(f, s)

	h.flush(jobs)
	first := h.awaitInvoice(inv, "uncertain")
	if first.trader == nil || first.resent {
		t.Fatalf("it may have been signed, so it keeps its number: %+v", first)
	}
	h.flush(jobs)
	if f.calls() != 1 {
		t.Fatal("an invoice in doubt must wait before it is re-sent")
	}
	h.age("invoices", inv, "3 minutes")
	h.flush(jobs) // the one automatic re-send, with the same number
	h.awaitCount(`SELECT count(*) FROM invoices WHERE id = $1 AND status = 'uncertain' AND resent AND attempts = 2`, []any{inv}, 1)
	if f.calls() != 2 || f.signs[1].TraderInvoiceNo != f.signs[0].TraderInvoiceNo {
		t.Fatalf("re-sent with the same number: %v", f.signs)
	}
	h.age("invoices", inv, "10 minutes")
	h.flush(jobs)
	if f.calls() != 2 {
		t.Fatalf("an invoice is re-sent only once; then a person decides: %d calls", f.calls())
	}
	r := h.do("POST", "/v1/invoices/"+inv+"/retry", s.access, nil)
	h.wantStatus(r, 409, "a shop cannot re-send an invoice in doubt")
}

func TestAnInvoiceInDoubtThatTheRetryReachesIsSigned(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	inv := h.owed(s, "TV001")
	f := &fakeSigner{sign: func(n int, r etims.SignRequest) (etims.Signed, error) {
		if n == 1 {
			return etims.Signed{}, failWith(etims.ResponseTimeout)
		}
		return etims.Signed{InvoiceNo: "77", ReceiptSignature: "S"}, nil
	}}
	jobs := h.invoicing(f, s)
	h.flush(jobs)
	first := h.awaitInvoice(inv, "uncertain")
	h.age("invoices", inv, "3 minutes")
	h.flush(jobs)
	row := h.awaitInvoice(inv, "generated")
	if *row.trader != *first.trader || *row.number != "77" {
		t.Fatalf("%+v vs %+v", row, first)
	}
}

func TestADuplicateAnswerMeansTheIntegratorAlreadyHasItSoTheReceiptIsFetched(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	good, broken := h.owed(s, "TV001"), h.owed(s, "TV001")
	f := &fakeSigner{}
	f.sign = func(n int, r etims.SignRequest) (etims.Signed, error) {
		if n <= 2 {
			return etims.Signed{}, failWith(etims.ResponseTimeout) // both invoices go in doubt
		}
		return etims.Signed{}, failWith(etims.Duplicate) // and on re-send the integrator says it already has them
	}
	f.lookup = func(no string) (etims.Signed, error) {
		var id string
		_ = h.st.DB.QueryRow(`SELECT id FROM invoices WHERE trader_invoice_no = $1 AND seller_id = $2`, no, s.id).Scan(&id)
		if id == good {
			return etims.Signed{InvoiceNo: "555", ReceiptSignature: "RECOVERED", QRURL: "https://qr/555"}, nil
		}
		return etims.Signed{}, failWith(etims.Request) // the receipt cannot be fetched for this one
	}
	jobs := h.invoicing(f, s)
	h.flush(jobs)
	h.awaitInvoice(good, "uncertain")
	h.awaitInvoice(broken, "uncertain")
	h.age("invoices", good, "3 minutes")
	h.age("invoices", broken, "3 minutes")
	h.flush(jobs)
	row := h.awaitInvoice(good, "generated")
	if *row.number != "555" {
		t.Fatalf("%+v", row)
	}
	if stuck := h.awaitInvoice(broken, "uncertain"); stuck.trader == nil {
		t.Fatalf("a duplicate whose receipt cannot be fetched stays in doubt, with its number: %+v", stuck)
	}
	if len(f.lookups) != 2 {
		t.Fatalf("lookups %v", f.lookups)
	}
	var sigs int
	_ = h.st.DB.QueryRow(`SELECT count(*) FROM invoices WHERE id IN ($1, $2) AND status = 'generated'`, good, broken).Scan(&sigs)
	if sigs != 1 {
		t.Fatal("exactly one was recovered")
	}
}

func TestAnInvoiceLeftSendingByACrashIsTreatedAsInDoubt(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	inv := h.owed(s, "TV001")
	year := time.Now().In(eatZone).Year()
	if _, err := h.st.DB.Exec(`UPDATE invoices SET status = 'sending', attempts = 1, trader_year = $2, trader_seq = 1, trader_invoice_no = $3, updated_at = now() - INTERVAL '10 minutes' WHERE id = $1`,
		inv, year, fmt.Sprintf("INV/%d/0001", year)); err != nil {
		t.Fatal(err)
	}
	f := &fakeSigner{}
	jobs := h.invoicing(f, s)
	h.flush(jobs)
	h.awaitInvoice(inv, "uncertain")
	if f.calls() != 0 {
		t.Fatal("an invoice found mid-send must not be re-sent in the same pass")
	}
	h.age("invoices", inv, "3 minutes")
	h.flush(jobs)
	row := h.awaitInvoice(inv, "generated")
	if *row.trader != fmt.Sprintf("INV/%d/0001", year) || f.signs[0].TraderInvoiceNo != *row.trader {
		t.Fatalf("it is re-sent under the number it already had: %+v", row)
	}
}

func TestWithoutAKRAPinNothingIsSentAndTheShopCanFixAndRetry(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", s.access, map[string]any{"kra_pin": ""}), 200, "clear PIN")
	inv := h.owed(s, "TV001")
	f := &fakeSigner{}
	jobs := h.invoicing(f, s)

	h.flush(jobs)
	row := h.awaitInvoice(inv, "failed")
	if f.calls() != 0 || row.error == "" {
		t.Fatalf("nothing is sent without a PIN: %d calls %+v", f.calls(), row)
	}
	g := h.do("GET", "/v1/invoices?status=failed", s.access, nil)
	if got := g.Body["invoices"].([]any); len(got) != 1 || got[0].(map[string]any)["last_error"] == nil {
		t.Fatalf("failed invoices are visible to the shop with the reason: %v", g.Body)
	}
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", s.access, map[string]any{"kra_pin": goodPin}), 200, "set PIN")
	h.wantStatus(h.do("POST", "/v1/invoices/"+inv+"/retry", h.newShop().access, nil), 404, "another shop's invoice")
	r := h.do("POST", "/v1/invoices/"+inv+"/retry", s.access, nil)
	h.wantStatus(r, 200, "retry")
	if dig(r.Body, "invoice", "status") != "pending" {
		t.Fatalf("%v", r.Body)
	}
	h.flush(jobs)
	h.awaitInvoice(inv, "generated")
	h.wantStatus(h.do("POST", "/v1/invoices/"+inv+"/retry", s.access, nil), 409, "only a failed invoice can be retried")
}

func TestConfigurationAndDataErrorsAreFinalUntilAPersonRetries(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 10, "TV001")
	for _, kind := range []etims.Kind{etims.Device, etims.InvalidData, etims.Request} {
		inv := h.owed(s, "TV001")
		f := &fakeSigner{sign: func(int, etims.SignRequest) (etims.Signed, error) { return etims.Signed{}, failWith(kind) }}
		jobs := h.invoicing(f, s)
		h.flush(jobs)
		row := h.awaitInvoice(inv, "failed")
		if row.trader != nil || row.attempts != 1 {
			t.Fatalf("%v: %+v", kind, row)
		}
		h.flush(jobs)
		if f.calls() != 1 {
			t.Fatalf("%v is not retried by itself", kind)
		}
		h.wantStatus(h.do("POST", "/v1/invoices/"+inv+"/retry", s.access, nil), 200, "retry")
		h.flush(jobs)
		h.awaitCount(`SELECT count(*) FROM invoices WHERE id = $1 AND status = 'failed' AND attempts = 1`, []any{inv}, 1) // sent once more after the retry reset it
		if f.calls() != 2 {
			t.Fatalf("%v: a retry sends again: %d", kind, f.calls())
		}
	}
}

func TestEachShopsInvoicesAreNumberedInOrderAndIndependently(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	a, b := h.newShop(), h.newShop()
	h.item(a, "A", 10, "A1")
	h.item(b, "B", 10, "B1")
	order := []string{h.owed(a, "A1"), h.owed(b, "B1"), h.owed(a, "A1"), h.owed(b, "B1"), h.owed(a, "A1")}
	f := &fakeSigner{}
	h.flush(h.invoicing(f, a, b))
	year := time.Now().In(eatZone).Year()
	want := map[string][]string{a.id: {"0001", "0002", "0003"}, b.id: {"0001", "0002"}}
	got := map[string][]string{}
	for _, id := range order {
		row := h.awaitInvoice(id, "generated")
		var seller string
		_ = h.st.DB.QueryRow(`SELECT seller_id::TEXT FROM invoices WHERE id = $1`, id).Scan(&seller)
		got[seller] = append(got[seller], (*row.trader)[len(fmt.Sprintf("INV/%d/", year)):])
	}
	for seller, nums := range want {
		if fmt.Sprint(got[seller]) != fmt.Sprint(nums) {
			t.Fatalf("shop %s: %v, want %v (in the order the sales were made)", seller, got[seller], nums)
		}
	}
}

type neverApplied struct{ invoicing.State }

func (neverApplied) WaitApplied(context.Context, string, time.Duration) bool { return false }

func TestNothingIsSentIfTheAttemptCannotBeRecorded(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	inv := h.owed(s, "TV001")
	f := &fakeSigner{}
	jobs := h.invoicing(f, s)
	jobs.State, jobs.ApplyWait = neverApplied{jobs.State}, 50*time.Millisecond
	h.flush(jobs) // logs the problem, sends nothing
	if f.calls() != 0 {
		t.Fatalf("an invoice was sent without a record of the attempt: %d calls", f.calls())
	}
	_ = inv
}

// The state machine is enforced where the data is written, not only by the job.
func TestInvoiceEventsCannotMoveAnInvoiceBackwards(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	inv := h.owed(s, "TV001")
	jobs := h.invoicing(&fakeSigner{}, s)
	h.flush(jobs)
	h.awaitInvoice(inv, "generated")

	emit := func(typ string, payload map[string]any) {
		t.Helper()
		payload["invoice_id"] = inv
		eid, err := h.srv.Emitter.Emit(context.Background(), typ, event.Actor{ID: lifecycle.SystemActorID, Role: "system"}, event.Subject{ID: inv, Type: "invoice"}, payload)
		if err != nil {
			t.Fatal(err)
		}
		if !h.st.WaitApplied(context.Background(), eid, 5*time.Second) {
			t.Fatalf("%s not applied", typ)
		}
	}
	before := h.invoiceRow(inv)
	emit("invoice.attempted", map[string]any{"trader_year": 2026, "trader_seq": 99})
	emit("invoice.failed", map[string]any{"error": "late"})
	emit("invoice.uncertain", map[string]any{"error": "late"})
	emit("invoice.deferred", map[string]any{"error": "late", "next_attempt_at": time.Now()})
	emit("invoice.requeued", map[string]any{})
	emit("invoice.signed", map[string]any{"invoice_no": "OTHER"}) // a second signature changes nothing
	after := h.invoiceRow(inv)
	if after.status != "generated" || *after.number != *before.number || *after.trader != *before.trader || after.attempts != before.attempts {
		t.Fatalf("a signed invoice was changed: %+v -> %+v", before, after)
	}
}

func TestErrorsFromTheIntegratorStayServerSide(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	inv := h.owed(s, "TV001")
	f := &fakeSigner{sign: func(int, etims.SignRequest) (etims.Signed, error) {
		return etims.Signed{}, &etims.Error{Kind: etims.InvalidData, Status: 400, Message: "buyer PIN is invalid"}
	}}
	h.flush(h.invoicing(f, s))
	row := h.awaitInvoice(inv, "failed")
	if row.error == "" {
		t.Fatal("the reason is kept for the shop")
	}
	r := h.do("GET", "/v1/invoices/"+inv, s.access, nil)
	if dig(r.Body, "invoice", "last_error") == nil {
		t.Fatalf("the shop is told why: %v", r.Body)
	}
	for _, leaked := range []string{"Bearer", "api_key", "seller_pin"} {
		if strings.Contains(fmt.Sprint(r.Body), leaked) {
			t.Fatalf("%q must not appear in an invoice answer: %v", leaked, r.Body)
		}
	}
}
