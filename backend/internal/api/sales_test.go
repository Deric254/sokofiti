package api_test

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
)

const goodPin = "P051234567K"

func tillNumber() string { return fmt.Sprintf("%06d", 100000+rand.Intn(900000)) }

// shop is a verified-enough shop with a till and a KRA PIN, selling from p.
type shop struct {
	access, id, till string
	at               place
}

func (h *harness) newShop() shop {
	h.t.Helper()
	at := randomBase()
	s := shop{access: h.sellerAt(at), till: tillNumber(), at: at}
	s.id = h.sellerID(s.access)
	r := h.do("PATCH", "/v1/sellers/me", s.access, map[string]any{"till_number": s.till, "kra_pin": goodPin})
	h.wantStatus(r, 200, "set till and PIN")
	return s
}

// item publishes a listing for the shop and sets its stock and short code.
func (h *harness) item(s shop, title string, qty int, code string) string {
	h.t.Helper()
	id := h.liveFor(s.access, s.at, title, nil)
	h.wantStatus(h.do("PUT", "/v1/listings/"+id+"/stock", s.access, map[string]any{"quantity": qty, "short_code": code}), 200, "set stock")
	return id
}

func (h *harness) stockOf(listing string) (qty int, status string) {
	h.t.Helper()
	if err := h.st.DB.QueryRow(`SELECT quantity, status FROM listings WHERE id = $1`, listing).Scan(&qty, &status); err != nil {
		h.t.Fatal(err)
	}
	return
}

// c2b delivers a customer payment to a till the way Safaricom does, and returns its receipt number.
func (h *harness) c2b(till, bill, amount string) (resp, string) {
	h.t.Helper()
	trans := receipt()
	return h.c2bTrans(trans, till, bill, amount), trans
}

func (h *harness) c2bTrans(trans, till, bill, amount string) resp {
	h.t.Helper()
	return h.post("/v1/payments/mpesa/c2b/"+cbSecret+"/confirmation", nil, map[string]any{
		"TransactionType": "Pay Bill", "TransID": trans, "TransTime": time.Now().In(time.FixedZone("EAT", 3*3600)).Format("20060102150405"),
		"TransAmount": amount, "BusinessShortCode": till, "BillRefNumber": bill, "InvoiceNumber": "", "OrgAccountBalance": "49197.00",
		"ThirdPartyTransID": "", "MSISDN": "254708***149", "FirstName": "John", "MiddleName": "", "LastName": "Doe",
	})
}

type saleRow struct {
	status, bill             string
	seller, listing, invoice *string
	amount                   int64
	stockApplied, oversold   bool
	payer                    string
}

func (h *harness) sale(trans string) saleRow {
	h.t.Helper()
	h.awaitCount(`SELECT count(*) FROM sales WHERE trans_id = $1`, []any{trans}, 1)
	var r saleRow
	if err := h.st.DB.QueryRow(`SELECT s.status, s.bill_ref, s.seller_id::TEXT, s.listing_id::TEXT, i.id::TEXT, s.amount_cents, s.stock_applied, s.oversold, s.payer_name
		FROM sales s LEFT JOIN invoices i ON i.sale_id = s.id WHERE s.trans_id = $1`, trans).
		Scan(&r.status, &r.bill, &r.seller, &r.listing, &r.invoice, &r.amount, &r.stockApplied, &r.oversold, &r.payer); err != nil {
		h.t.Fatal(err)
	}
	return r
}

func TestAShopRegistersItsTillAndKRAPin(t *testing.T) {
	h := newHarness(t)
	access := h.sellerAt(randomBase())
	till := tillNumber()
	r := h.do("PATCH", "/v1/sellers/me", access, map[string]any{"till_number": till, "kra_pin": " p051234567k "})
	h.wantStatus(r, 200, "set")
	if dig(r.Body, "seller", "till_number") != till || dig(r.Body, "seller", "kra_pin") != goodPin {
		t.Fatalf("%v (the PIN is stored in capitals)", r.Body)
	}
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", access, map[string]any{"shop_name": "Renamed"}), 200, "rename")
	if got := dig(h.do("GET", "/v1/sellers/me", access, nil).Body, "seller", "till_number"); got != till {
		t.Fatalf("an update that does not mention the till must leave it alone: %v", got)
	}
	for name, body := range map[string]map[string]any{
		"short till": {"till_number": "1234"}, "long till": {"till_number": "12345678"}, "till letters": {"till_number": "12a45"},
		"pin lowercase digits": {"kra_pin": "P05123456K"}, "pin prefix": {"kra_pin": "B051234567K"}, "pin junk": {"kra_pin": "nope"},
	} {
		h.wantStatus(h.do("PATCH", "/v1/sellers/me", access, body), 400, name)
	}
	other := h.sellerAt(randomBase())
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", other, map[string]any{"till_number": till}), 409, "another shop's till")
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", access, map[string]any{"till_number": "", "kra_pin": ""}), 200, "clear")
	r = h.do("GET", "/v1/sellers/me", access, nil)
	if dig(r.Body, "seller", "till_number") != nil || dig(r.Body, "seller", "kra_pin") != nil {
		t.Fatalf("cleared values must be gone: %v", r.Body)
	}
	h.wantStatus(h.do("PATCH", "/v1/sellers/me", other, map[string]any{"till_number": till}), 200, "a freed till can be registered by another shop")
}

func TestStockAndShortCodeRules(t *testing.T) {
	h := newHarness(t)
	s := h.newShop()
	a := h.item(s, "Samsung TV", 3, "TV001")
	b := h.liveFor(s.access, s.at, "LG TV", nil)

	got := h.do("GET", "/v1/listings/"+a, s.access, nil)
	if dig(got.Body, "listing", "quantity") != float64(3) || dig(got.Body, "listing", "short_code") != "TV001" {
		t.Fatalf("%v", got.Body)
	}
	if q, _ := h.stockOf(b); q != 1 {
		t.Fatalf("a new listing has one in stock: %d", q)
	}
	h.wantStatus(h.do("PUT", "/v1/listings/"+b+"/stock", s.access, map[string]any{"short_code": "tv001"}), 409, "the same code in another case")
	h.wantStatus(h.do("PUT", "/v1/listings/"+a+"/stock", s.access, map[string]any{"short_code": "TV001"}), 200, "re-saving its own code")
	other := h.newShop()
	h.item(other, "Other TV", 1, "TV001") // another shop may use the same code
	for name, body := range map[string]map[string]any{
		"nothing": {}, "negative": {"quantity": -1}, "too many": {"quantity": 100001}, "space": {"short_code": "has space"},
		"long": {"short_code": "waytoolongcode1"}, "leading hyphen": {"short_code": "-x"}, "unknown field": {"quantity": 1, "price": 5},
	} {
		h.wantStatus(h.do("PUT", "/v1/listings/"+b+"/stock", s.access, body), 400, name)
	}
	h.wantStatus(h.do("PUT", "/v1/listings/"+b+"/stock", other.access, map[string]any{"quantity": 2}), 404, "someone else's listing")
	h.wantStatus(h.do("PUT", "/v1/listings/"+b+"/stock", "", map[string]any{"quantity": 2}), 401, "anonymous")
	h.wantStatus(h.do("PUT", "/v1/listings/nope/stock", s.access, map[string]any{"quantity": 2}), 400, "bad id")
	h.wantStatus(h.do("PUT", "/v1/listings/"+b+"/stock", s.access, map[string]any{"short_code": ""}), 200, "clearing a code")
	if _, err := h.st.DB.Exec(`UPDATE listings SET status = 'sold' WHERE id = $1`, b); err != nil {
		t.Fatal(err)
	}
	h.wantStatus(h.do("PUT", "/v1/listings/"+b+"/stock", s.access, map[string]any{"quantity": 5}), 409, "a sold listing's stock is a record")
	draft := h.draftAt(s.access, s.at)
	h.wantStatus(h.do("PUT", "/v1/listings/"+draft+"/stock", s.access, map[string]any{"quantity": 4, "short_code": "DRAFT1"}), 200, "a draft can be stocked")
}

func TestATillPaymentIsMatchedToTheListingAndTakesOneFromStock(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	id := h.item(s, "Samsung TV 43 inch", 3, "TV001")

	r, trans := h.c2b(s.till, "tv001", "34500.00") // the customer typed it in lower case
	h.wantStatus(r, 200, "confirmation")
	if r.Body["ResultCode"] != "0" {
		t.Fatalf("Safaricom must be answered ResultCode \"0\": %v", r.Body)
	}
	sale := h.sale(trans)
	if sale.status != "completed" || *sale.listing != id || *sale.seller != s.id || sale.amount != 3450000 || sale.payer != "John Doe" || !sale.stockApplied || sale.oversold || sale.invoice == nil {
		t.Fatalf("%+v", sale)
	}
	if q, st := h.stockOf(id); q != 2 || st != "published" {
		t.Fatalf("stock %d status %s", q, st)
	}

	// Safaricom delivers the same payment again: nothing changes.
	h.wantStatus(h.c2bTrans(trans, s.till, "tv001", "34500.00"), 200, "redelivery")
	time.Sleep(300 * time.Millisecond)
	h.awaitCount(`SELECT count(*) FROM sales WHERE trans_id = $1`, []any{trans}, 1)
	h.awaitCount(`SELECT count(*) FROM invoices WHERE seller_id = $1`, []any{s.id}, 1)
	if q, _ := h.stockOf(id); q != 2 {
		t.Fatalf("a redelivery took stock again: %d", q)
	}

	list := h.do("GET", "/v1/sales", s.access, nil)
	h.wantStatus(list, 200, "sales")
	sales := list.Body["sales"].([]any)
	if len(sales) != 1 || dig(sales[0].(map[string]any), "invoice", "status") != "pending" || sales[0].(map[string]any)["amount_cents"] != float64(3450000) {
		t.Fatalf("%v", list.Body)
	}
}

func TestTheLastUnitMarksTheListingSoldAndAnExtraPaymentIsOversold(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	id := h.item(s, "Last TV", 1, "LAST1")

	_, first := h.c2b(s.till, "LAST1", "100")
	if sale := h.sale(first); sale.status != "completed" || sale.oversold {
		t.Fatalf("%+v", sale)
	}
	if q, st := h.stockOf(id); q != 0 || st != "sold" {
		t.Fatalf("the last unit sells the listing: %d %s", q, st)
	}
	var soldAt *time.Time
	if err := h.st.DB.QueryRow(`SELECT sold_at FROM listings WHERE id = $1`, id).Scan(&soldAt); err != nil || soldAt == nil {
		t.Fatalf("sold_at must be set: %v", err)
	}
	// someone pays for it anyway: the money is real, so it is recorded and invoiced, but nothing goes negative
	_, second := h.c2b(s.till, "LAST1", "100")
	sale := h.sale(second)
	if sale.status != "completed" || !sale.oversold || sale.invoice == nil {
		t.Fatalf("%+v", sale)
	}
	if q, st := h.stockOf(id); q != 0 || st != "sold" {
		t.Fatalf("%d %s", q, st)
	}
}

func TestPaymentsThatCannotBeMatchedAreKeptForTheShopToResolve(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 1, "TV001")

	_, noCode := h.c2b(s.till, "WRONG", "50")
	_, blank := h.c2b(s.till, "", "50")
	for _, trans := range []string{noCode, blank} {
		sale := h.sale(trans)
		if sale.status != "unmatched" || *sale.seller != s.id || sale.listing != nil || sale.invoice != nil || sale.stockApplied {
			t.Fatalf("a payment to a known till with an unknown reference belongs to that shop, unmatched: %+v", sale)
		}
	}
	_, strangerTill := h.c2b(tillNumber(), "TV001", "50")
	if sale := h.sale(strangerTill); sale.status != "unmatched" || sale.seller != nil {
		t.Fatalf("an unknown till is kept, with no owner: %+v", sale)
	}
	un := h.do("GET", "/v1/sales?status=unmatched", s.access, nil)
	if got := len(un.Body["sales"].([]any)); got != 2 {
		t.Fatalf("the shop sees its own two unmatched payments, never another's: %d", got)
	}
	if q, _ := h.stockOf(h.mustListingByCode(s.id, "TV001")); q != 1 {
		t.Fatal("an unmatched payment must not touch stock")
	}
}

func (h *harness) mustListingByCode(seller, code string) string {
	h.t.Helper()
	var id string
	if err := h.st.DB.QueryRow(`SELECT id FROM listings WHERE seller_id = $1 AND lower(short_code) = lower($2)`, seller, code).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	return id
}

func TestWithoutATillTheCodeMustNameExactlyOneListing(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	a, b := h.newShop(), h.newShop()
	unique, shared := "U"+strings.ToUpper(uniq()[:6]), "S"+strings.ToUpper(uniq()[:6])
	idA := h.item(a, "A item", 2, unique)
	h.item(a, "A shared", 2, shared)
	h.item(b, "B shared", 2, shared)

	_, t1 := h.c2b("", unique, "10")
	if sale := h.sale(t1); sale.status != "completed" || *sale.listing != idA || *sale.seller != a.id {
		t.Fatalf("%+v", sale)
	}
	_, t2 := h.c2b("", shared, "10")
	if sale := h.sale(t2); sale.status != "unmatched" || sale.seller != nil {
		t.Fatalf("a code two shops use cannot be attributed to either: %+v", sale)
	}
	// and with a till the same code is unambiguous
	_, t3 := h.c2b(b.till, shared, "10")
	if sale := h.sale(t3); sale.status != "completed" || *sale.seller != b.id {
		t.Fatalf("%+v", sale)
	}
}

func TestTheWebhooksAreAuthenticatedAndValidateWhatTheyAccept(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	h.item(s, "TV", 5, "TV001")
	good := map[string]any{"TransID": receipt(), "TransAmount": "10.00", "BusinessShortCode": s.till, "BillRefNumber": "TV001"}

	for _, kind := range []string{"confirmation", "validation"} {
		h.wantStatus(h.post("/v1/payments/mpesa/c2b/wrong-secret-abcdefghijklmnop/"+kind, nil, good), 404, kind+" with a wrong secret")
	}
	v := h.post("/v1/payments/mpesa/c2b/"+cbSecret+"/validation", nil, good)
	h.wantStatus(v, 200, "validation")
	if v.Body["ResultCode"] != "0" {
		t.Fatalf("validation accepts every payment: %v", v.Body)
	}
	if n := 0; h.st.DB.QueryRow(`SELECT count(*) FROM sales WHERE trans_id = $1`, good["TransID"]).Scan(&n) != nil || n != 0 {
		t.Fatal("validation must record nothing")
	}
	post := func(m map[string]any) resp {
		body := map[string]any{}
		for k, v := range good {
			body[k] = v
		}
		for k, v := range m {
			body[k] = v
		}
		return h.post("/v1/payments/mpesa/c2b/"+cbSecret+"/confirmation", nil, body)
	}
	for name, m := range map[string]map[string]any{
		"no receipt": {"TransID": ""}, "bad receipt": {"TransID": "abc"}, "lowercase receipt": {"TransID": "rktqdm7w6s"},
		"zero amount": {"TransAmount": "0"}, "negative": {"TransAmount": "-5"}, "words": {"TransAmount": "ten"}, "huge": {"TransAmount": "250000.01"},
		"no amount": {"TransAmount": nil},
	} {
		h.wantStatus(post(m), 400, name)
	}
	h.wantStatus(h.post("/v1/payments/mpesa/c2b/"+cbSecret+"/confirmation", nil, `not json`), 400, "garbage")
	// a number instead of a string, and a numeric shortcode, are both accepted
	num := receipt()
	h.wantStatus(post(map[string]any{"TransID": num, "TransAmount": 120.5, "BusinessShortCode": 0}), 200, "numeric fields")
	if sale := h.sale(num); sale.amount != 12050 {
		t.Fatalf("%+v", sale)
	}
	h.wantStatus(h.post("/v1/payments/mpesa/c2b/x/confirmation", nil, good), 404, "no secret configured for this path")
	h.srv.CallbackSecret = ""
	h.wantStatus(h.post("/v1/payments/mpesa/c2b/"+cbSecret+"/confirmation", nil, good), 404, "payments not configured")
}

func TestAShopCanAssignAnUnmatchedPaymentToItsOwnListing(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s, other := h.newShop(), h.newShop()
	id := h.item(s, "TV", 2, "TV001")
	foreign := h.item(other, "Other TV", 2, "TV009")
	_, trans := h.c2b(s.till, "forgot the code", "100")
	sale := h.sale(trans)
	var saleID string
	if err := h.st.DB.QueryRow(`SELECT id FROM sales WHERE trans_id = $1`, trans).Scan(&saleID); err != nil {
		t.Fatal(err)
	}

	h.wantStatus(h.do("POST", "/v1/sales/"+saleID+"/assign", s.access, map[string]any{"listing_id": foreign}), 404, "another shop's listing")
	h.wantStatus(h.do("POST", "/v1/sales/"+saleID+"/assign", other.access, map[string]any{"listing_id": foreign}), 404, "another shop's sale")
	h.wantStatus(h.do("POST", "/v1/sales/"+saleID+"/assign", s.access, map[string]any{"listing_id": "nope"}), 400, "bad id")
	h.wantStatus(h.do("POST", "/v1/sales/"+saleID+"/assign", "", map[string]any{"listing_id": id}), 401, "anonymous")
	if q, _ := h.stockOf(id); q != 2 || sale.status != "unmatched" {
		t.Fatal("failed attempts must change nothing")
	}

	r := h.do("POST", "/v1/sales/"+saleID+"/assign", s.access, map[string]any{"listing_id": id})
	h.wantStatus(r, 200, "assign")
	if dig(r.Body, "sale", "status") != "completed" || dig(r.Body, "sale", "listing_id") != id || dig(r.Body, "sale", "invoice", "status") != "pending" {
		t.Fatalf("%v", r.Body)
	}
	if q, _ := h.stockOf(id); q != 1 {
		t.Fatalf("assigning takes one from stock: %d", q)
	}
	h.wantStatus(h.do("POST", "/v1/sales/"+saleID+"/assign", s.access, map[string]any{"listing_id": id}), 409, "already matched")
	if q, _ := h.stockOf(id); q != 1 {
		t.Fatal("assigning twice took stock twice")
	}
}

func TestSimultaneousDeliveriesOfOnePaymentAreOneSale(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	id := h.item(s, "TV", 5, "TV001")
	trans := receipt()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); h.c2bTrans(trans, s.till, "TV001", "10") }()
	}
	wg.Wait()
	h.sale(trans)
	time.Sleep(400 * time.Millisecond)
	h.awaitCount(`SELECT count(*) FROM sales WHERE trans_id = $1`, []any{trans}, 1)
	h.awaitCount(`SELECT count(*) FROM invoices WHERE seller_id = $1`, []any{s.id}, 1)
	if q, _ := h.stockOf(id); q != 4 {
		t.Fatalf("eight deliveries of one payment took %d from stock", 5-q)
	}
}

func TestConcurrentPaymentsNeverTakeMoreThanIsInStock(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s := h.newShop()
	id := h.item(s, "Hot item", 5, "HOT1")
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); h.c2b(s.till, "HOT1", "10") }()
	}
	wg.Wait()
	h.awaitCount(`SELECT count(*) FROM sales WHERE seller_id = $1`, []any{s.id}, 12)
	h.awaitCount(`SELECT count(*) FROM sales WHERE seller_id = $1 AND NOT oversold`, []any{s.id}, 5)
	h.awaitCount(`SELECT count(*) FROM sales WHERE seller_id = $1 AND oversold`, []any{s.id}, 7)
	h.awaitCount(`SELECT count(*) FROM invoices WHERE seller_id = $1`, []any{s.id}, 12) // every payment is real money
	if q, st := h.stockOf(id); q != 0 || st != "sold" {
		t.Fatalf("%d %s", q, st)
	}
}

// The rules live where the data is written: a replayed or forged sale event cannot take stock twice.
func TestTheDatabaseTakesStockOncePerPayment(t *testing.T) {
	h := newHarness(t)
	s := h.newShop()
	id := h.item(s, "TV", 5, "TV001")
	trans := receipt()
	emit := func() string {
		t.Helper()
		sale := event.NewUUID()
		eid, err := h.srv.Emitter.Emit(context.Background(), "sale.recorded", event.Actor{ID: lifecycle.SystemActorID, Role: "system"}, event.Subject{ID: sale, Type: "sale"}, map[string]any{
			"sale_id": sale, "invoice_id": event.NewUUID(), "seller_id": s.id, "listing_id": id, "trans_id": trans, "amount_cents": 10000,
			"bill_ref": "TV001", "business_shortcode": s.till, "paid_at": time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		if !h.st.WaitApplied(context.Background(), eid, 5*time.Second) {
			t.Fatal("not applied")
		}
		return sale
	}
	emit()
	emit() // the same receipt again, as a different event
	h.awaitCount(`SELECT count(*) FROM sales WHERE trans_id = $1`, []any{trans}, 1)
	h.awaitCount(`SELECT count(*) FROM invoices WHERE seller_id = $1`, []any{s.id}, 1)
	if q, _ := h.stockOf(id); q != 4 {
		t.Fatalf("stock %d", q)
	}
}

func TestSalesAndInvoicesArePagedFilteredAndPrivate(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	s, other := h.newShop(), h.newShop()
	h.item(s, "TV", 10, "TV001")
	var transIDs []string
	for i := 0; i < 5; i++ {
		_, tr := h.c2b(s.till, "TV001", "10")
		h.sale(tr)
		transIDs = append(transIDs, tr)
	}
	_, un := h.c2b(s.till, "nope", "10")
	h.sale(un)

	var seen []string
	cursor := ""
	for pages := 0; pages < 6; pages++ {
		r := h.do("GET", "/v1/sales?limit=2"+cursor, s.access, nil)
		h.wantStatus(r, 200, "page")
		for _, x := range r.Body["sales"].([]any) {
			seen = append(seen, x.(map[string]any)["trans_id"].(string))
		}
		next, _ := r.Body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = "&cursor=" + next
	}
	if len(seen) != 6 {
		t.Fatalf("every sale exactly once: %v", seen)
	}
	if got := h.do("GET", "/v1/sales?status=completed&limit=100", s.access, nil).Body["sales"].([]any); len(got) != 5 {
		t.Fatalf("%d", len(got))
	}
	for _, q := range []string{"?status=bogus", "?limit=0", "?limit=101", "?cursor=zzz"} {
		h.wantStatus(h.do("GET", "/v1/sales"+q, s.access, nil), 400, q)
		h.wantStatus(h.do("GET", "/v1/invoices"+q, s.access, nil), 400, "invoices "+q)
	}
	if got := h.do("GET", "/v1/sales", other.access, nil).Body["sales"].([]any); len(got) != 0 {
		t.Fatalf("another shop's sales leaked: %v", got)
	}
	h.wantStatus(h.do("GET", "/v1/sales", h.signupAccess(), nil), 404, "no shop")
	h.wantStatus(h.do("GET", "/v1/sales", "", nil), 401, "anonymous")

	inv := h.do("GET", "/v1/invoices?status=pending&limit=100", s.access, nil)
	invs := inv.Body["invoices"].([]any)
	if len(invs) != 5 {
		t.Fatalf("five matched sales, five pending invoices: %d", len(invs))
	}
	id := invs[0].(map[string]any)["id"].(string)
	h.wantStatus(h.do("GET", "/v1/invoices/"+id, s.access, nil), 200, "own invoice")
	h.wantStatus(h.do("GET", "/v1/invoices/"+id, other.access, nil), 404, "another shop's invoice")
	h.wantStatus(h.do("GET", "/v1/invoices/nope", s.access, nil), 400, "bad id")
	if got := h.do("GET", "/v1/invoices?status=generated", s.access, nil).Body["invoices"].([]any); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}
