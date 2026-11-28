package materialize

import (
	"strings"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

const (
	sSale    = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	sListing = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	sInvoice = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	sSeller  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

func recorded(overrides string) event.Event {
	base := `"sale_id":"` + sSale + `","invoice_id":"` + sInvoice + `","seller_id":"` + sSeller + `","listing_id":"` + sListing +
		`","trans_id":"RKTQDM7W6S","amount_cents":3450000,"bill_ref":"TV001","business_shortcode":"600638","msisdn":"254708***149","payer_name":"John Doe","paid_at":"2026-10-18T11:30:00Z"`
	return subj("sale.recorded", sSale, "sale", `{`+base+overrides+`}`)
}

func joined(stmts []Stmt) string {
	var b strings.Builder
	for _, s := range stmts {
		b.WriteString(s.SQL + "\n")
	}
	return b.String()
}

func TestAMatchedSaleRecordsTakesStockAndQueuesTheInvoiceInOrder(t *testing.T) {
	stmts, err := Reduce(recorded(""))
	if err != nil || len(stmts) != 5 {
		t.Fatalf("%v, %d statements", err, len(stmts))
	}
	for i, want := range []string{"INSERT INTO sales", "SET oversold = true", "SET quantity = quantity - 1", "INSERT INTO invoices", "SET stock_applied = true"} {
		if !strings.Contains(stmts[i].SQL, want) {
			t.Errorf("statement %d should contain %q:\n%s", i, want, stmts[i].SQL)
		}
	}
	if !strings.Contains(stmts[0].SQL, "ON CONFLICT DO NOTHING") {
		t.Error("a payment delivered twice must be one sale")
	}
	for _, i := range []int{1, 2, 3, 4} {
		if !strings.Contains(stmts[i].SQL, "NOT stock_applied") && !strings.Contains(stmts[i].SQL, "NOT s.stock_applied") {
			t.Errorf("statement %d is not guarded by stock_applied, so a replay would apply it twice:\n%s", i, stmts[i].SQL)
		}
	}
	if !strings.Contains(stmts[2].SQL, "quantity > 0") || !strings.Contains(stmts[2].SQL, "THEN 'sold'") {
		t.Errorf("stock never goes below zero, and the last one marks the listing sold:\n%s", stmts[2].SQL)
	}
}

func TestAnUnmatchedSaleIsKeptButMovesNothing(t *testing.T) {
	e := subj("sale.recorded", sSale, "sale", `{"sale_id":"`+sSale+`","trans_id":"RKTQDM7W6S","amount_cents":10000,"paid_at":"2026-10-18T11:30:00Z"}`)
	stmts, err := Reduce(e)
	if err != nil || len(stmts) != 1 || !strings.Contains(stmts[0].SQL, "INSERT INTO sales") {
		t.Fatalf("%v %d", err, len(stmts))
	}
	if stmts[0].Args[3] != nil || stmts[0].Args[2] != nil || stmts[0].Args[10] != "unmatched" {
		t.Fatalf("no seller, no listing, status unmatched: %v", stmts[0].Args)
	}
	// the shop is known but the listing is not
	e = subj("sale.recorded", sSale, "sale", `{"sale_id":"`+sSale+`","seller_id":"`+sSeller+`","trans_id":"RKTQDM7W6S","amount_cents":10000,"paid_at":"2026-10-18T11:30:00Z"}`)
	if stmts, err = Reduce(e); err != nil || len(stmts) != 1 || stmts[0].Args[2] != sSeller || stmts[0].Args[10] != "unmatched" {
		t.Fatalf("%v %+v", err, stmts)
	}
}

func TestSaleRecordedRejectsWhatCanNeverBeApplied(t *testing.T) {
	bad := map[string]event.Event{
		"bad receipt":             recorded(`,"trans_id":"abc"`),
		"zero amount":             recorded(`,"amount_cents":0`),
		"huge amount":             recorded(`,"amount_cents":25000100`),
		"matched without invoice": subj("sale.recorded", sSale, "sale", `{"sale_id":"`+sSale+`","seller_id":"`+sSeller+`","listing_id":"`+sListing+`","trans_id":"RKTQDM7W6S","amount_cents":1,"paid_at":"2026-10-18T11:30:00Z"}`),
		"matched without seller":  subj("sale.recorded", sSale, "sale", `{"sale_id":"`+sSale+`","invoice_id":"`+sInvoice+`","listing_id":"`+sListing+`","trans_id":"RKTQDM7W6S","amount_cents":1,"paid_at":"2026-10-18T11:30:00Z"}`),
		"no time":                 recorded(`,"paid_at":"0001-01-01T00:00:00Z"`),
		"long ref":                recorded(`,"bill_ref":"` + strings.Repeat("x", 41) + `"`),
		"seller not uuid":         recorded(`,"seller_id":"x"`),
		"subject mismatch":        subj("sale.recorded", sSeller, "sale", `{"sale_id":"`+sSale+`","trans_id":"RKTQDM7W6S","amount_cents":1,"paid_at":"2026-10-18T11:30:00Z"}`),
		"wrong subject type":      subj("sale.recorded", sSale, "payment", `{"sale_id":"`+sSale+`","trans_id":"RKTQDM7W6S","amount_cents":1,"paid_at":"2026-10-18T11:30:00Z"}`),
	}
	for name, e := range bad {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestAssigningAnUnmatchedSaleIsGuardedAndAppliesOnce(t *testing.T) {
	stmts, err := Reduce(subj("sale.assigned", sSale, "sale", `{"listing_id":"`+sListing+`","invoice_id":"`+sInvoice+`"}`))
	if err != nil || len(stmts) != 5 {
		t.Fatalf("%v %d", err, len(stmts))
	}
	first := stmts[0].SQL
	for _, want := range []string{"status = 'unmatched'", "seller_id IS NOT NULL", "l.seller_id = sales.seller_id"} {
		if !strings.Contains(first, want) {
			t.Errorf("assignment lacks %q:\n%s", want, first)
		}
	}
	if !strings.Contains(joined(stmts[1:]), "NOT stock_applied") {
		t.Error("the stock and invoice steps share the same once-only guard as a delivered sale")
	}
	for name, e := range map[string]event.Event{
		"no listing": subj("sale.assigned", sSale, "sale", `{"invoice_id":"`+sInvoice+`"}`),
		"no invoice": subj("sale.assigned", sSale, "sale", `{"listing_id":"`+sListing+`"}`),
		"subject":    subj("sale.assigned", sSale, "listing", `{"listing_id":"`+sListing+`","invoice_id":"`+sInvoice+`"}`),
	} {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestStockSetValidation(t *testing.T) {
	ok := func(payload string) bool {
		_, err := Reduce(subj("listing.stock_set", sListing, "listing", payload))
		return err == nil
	}
	for _, good := range []string{`{"quantity":0}`, `{"quantity":100000}`, `{"short_code":"TV-001"}`, `{"short_code":""}`, `{"quantity":3,"short_code":"a1"}`} {
		if !ok(good) {
			t.Errorf("rejected %s", good)
		}
	}
	for _, bad := range []string{`{}`, `{"quantity":-1}`, `{"quantity":100001}`, `{"short_code":"has space"}`, `{"short_code":"-lead"}`, `{"short_code":"waytoolongcode1"}`, `{"short_code":"é"}`} {
		if ok(bad) {
			t.Errorf("accepted %s", bad)
		}
	}
	stmts, _ := Reduce(subj("listing.stock_set", sListing, "listing", `{"quantity":3}`))
	if !strings.Contains(stmts[0].SQL, "status IN ('draft', 'published', 'flagged')") {
		t.Error("a sold or expired listing's stock is a record, not stock")
	}
	if _, err := Reduce(subj("listing.stock_set", sListing, "seller", `{"quantity":3}`)); err == nil {
		t.Error("the subject must be the listing")
	}
}

func TestSellerUpdatedAcceptsTillAndKRAPin(t *testing.T) {
	ok := func(payload string) bool {
		_, err := Reduce(subj("seller.updated", sSeller, "seller", payload))
		return err == nil
	}
	for _, good := range []string{`{"till_number":"600638"}`, `{"till_number":"12345"}`, `{"till_number":""}`, `{"kra_pin":"P051234567K"}`, `{"kra_pin":"A000000000Z"}`, `{"kra_pin":""}`} {
		if !ok(good) {
			t.Errorf("rejected %s", good)
		}
	}
	for _, bad := range []string{`{"till_number":"1234"}`, `{"till_number":"12345678"}`, `{"till_number":"12a45"}`, `{"kra_pin":"p051234567k"}`, `{"kra_pin":"B051234567K"}`, `{"kra_pin":"P05123456K"}`, `{"kra_pin":"P0512345678"}`} {
		if ok(bad) {
			t.Errorf("accepted %s", bad)
		}
	}
	stmts, _ := Reduce(subj("seller.updated", sSeller, "seller", `{"shop_name":"New name"}`))
	if !strings.Contains(stmts[0].SQL, "WHEN $5::TEXT IS NULL THEN till_number") || stmts[0].Args[4] != (*string)(nil) {
		t.Errorf("an update that does not mention the till must leave it alone: %v", stmts[0].Args)
	}
}

func invoiceEv(typ, payload string) event.Event {
	return subj(typ, sInvoice, "invoice", `{"invoice_id":"`+sInvoice+`"`+payload+`}`)
}

func TestInvoiceStepsMoveForwardOnlyFromTheStatesTheyFollow(t *testing.T) {
	cases := []struct {
		typ, payload, from, to string
	}{
		{"invoice.attempted", `,"trader_year":2026,"trader_seq":7`, "'pending', 'uncertain'", "'sending'"},
		{"invoice.signed", `,"invoice_no":"42","receipt_signature":"S","qr_url":"https://q"`, "'sending', 'uncertain'", "'generated'"},
		{"invoice.uncertain", `,"error":"timeout"`, "'sending'", "'uncertain'"},
		{"invoice.requeued", ``, "status = 'failed'", "'pending'"},
	}
	for _, tc := range cases {
		stmts, err := Reduce(invoiceEv(tc.typ, tc.payload))
		if err != nil || len(stmts) != 1 {
			t.Fatalf("%s: %v %d", tc.typ, err, len(stmts))
		}
		if !strings.Contains(stmts[0].SQL, tc.from) || !strings.Contains(stmts[0].SQL, tc.to) {
			t.Errorf("%s must lead to %s only from %s:\n%s", tc.typ, tc.to, tc.from, stmts[0].SQL)
		}
	}
}

func TestInvoiceNumbersAreGivenBackOnlyWhenTheIntegratorNeverSawTheInvoice(t *testing.T) {
	deferred, err := Reduce(invoiceEv("invoice.deferred", `,"error":"unreachable","next_attempt_at":"2026-10-18T12:00:00Z"`))
	if err != nil || len(deferred) != 2 {
		t.Fatalf("%v %d", err, len(deferred))
	}
	if !strings.Contains(deferred[0].SQL, "trader_seq = NULL") || !strings.Contains(deferred[0].SQL, "NOT resent") ||
		strings.Contains(deferred[1].SQL, "trader_seq = NULL") || !strings.Contains(deferred[1].SQL, "AND resent") {
		t.Errorf("a first attempt gives its number back; one that was already in doubt keeps it:\n%s\n%s", deferred[0].SQL, deferred[1].SQL)
	}
	failed, err := Reduce(invoiceEv("invoice.failed", `,"error":"invalid PIN"`))
	if err != nil || len(failed) != 3 {
		t.Fatalf("%v %d", err, len(failed))
	}
	if !strings.Contains(failed[0].SQL, "trader_seq = NULL") || !strings.Contains(failed[0].SQL, "NOT resent") {
		t.Errorf("a failure the integrator never accepted releases the number:\n%s", failed[0].SQL)
	}
	for _, s := range failed[1:] {
		if strings.Contains(s.SQL, "trader_seq = NULL") {
			t.Errorf("an invoice that was in doubt keeps its number:\n%s", s.SQL)
		}
	}
}

func TestInvoiceEventValidation(t *testing.T) {
	for name, e := range map[string]event.Event{
		"attempt without number": invoiceEv("invoice.attempted", ``),
		"attempt seq zero":       invoiceEv("invoice.attempted", `,"trader_year":2026,"trader_seq":0`),
		"attempt odd year":       invoiceEv("invoice.attempted", `,"trader_year":1999,"trader_seq":1`),
		"signed without number":  invoiceEv("invoice.signed", `,"receipt_signature":"x"`),
		"deferred without time":  invoiceEv("invoice.deferred", `,"error":"x"`),
		"subject mismatch":       subj("invoice.failed", sSale, "invoice", `{"invoice_id":"`+sInvoice+`"}`),
		"subject type":           subj("invoice.failed", sInvoice, "sale", `{"invoice_id":"`+sInvoice+`"}`),
	} {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	long, _ := Reduce(invoiceEv("invoice.failed", `,"error":"`+strings.Repeat("é", 500)+`"`))
	if got := long[0].Args[1].(string); len([]rune(got)) != 300 {
		t.Errorf("the error text is bounded: %d", len([]rune(got)))
	}
}
