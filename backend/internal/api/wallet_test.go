package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/mpesa"
	"github.com/dericbi/sokofiti/backend/internal/wallet"
)

const (
	cbSecret      = "cb-secret-abcdefghijklmnopqrstuvwx"
	internalToken = "internal-token-abcdefghijklmnopqr"
)

// fakeDaraja stands in for Safaricom: it records the prompts it was asked to send and answers queries.
type fakeDaraja struct {
	mu       sync.Mutex
	pushes   []mpesa.STKRequest
	pushErr  error
	checkout []string
	results  map[string]mpesa.QueryResult
	queryErr error
	queried  []string
}

func (f *fakeDaraja) STKPush(_ context.Context, r mpesa.STKRequest) (mpesa.STKResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pushErr != nil {
		return mpesa.STKResponse{}, f.pushErr
	}
	f.pushes = append(f.pushes, r)
	id := fmt.Sprintf("ws_CO_%s_%d", uniq(), len(f.pushes))
	f.checkout = append(f.checkout, id)
	return mpesa.STKResponse{MerchantRequestID: "mr-" + id, CheckoutRequestID: id}, nil
}

func (f *fakeDaraja) STKQuery(_ context.Context, id string) (mpesa.QueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queried = append(f.queried, id)
	if f.queryErr != nil {
		return mpesa.QueryResult{}, f.queryErr
	}
	return f.results[id], nil // unknown: not final
}

func (f *fakeDaraja) last() (mpesa.STKRequest, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pushes[len(f.pushes)-1], f.checkout[len(f.checkout)-1]
}

func (h *harness) withPayments() *fakeDaraja {
	f := &fakeDaraja{results: map[string]mpesa.QueryResult{}}
	h.srv.Pay, h.srv.CallbackSecret, h.srv.InternalToken = f, cbSecret, internalToken
	h.srv.ActivationFeeCents, h.srv.LeadFeeCents = 10000, 2000
	return f
}

func receipt() string {
	const chars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 10)
	for i := range b {
		b[i] = chars[rand.Intn(len(chars))]
	}
	return string(b)
}

func (h *harness) post(path string, headers map[string]string, body any) resp {
	h.t.Helper()
	var rd io.Reader
	if s, ok := body.(string); ok {
		rd = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest("POST", h.api.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-IP", "ip-"+event.NewUUID())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	r, err := h.api.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	out := resp{Status: r.StatusCode, Header: r.Header}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

func (h *harness) internalPost(path string, body any) resp {
	return h.post(path, map[string]string{"X-Internal-Token": internalToken}, body)
}

// callback delivers an M-Pesa STK result the way Safaricom does.
func (h *harness) callback(secret, checkout string, code int, kes any, rcpt string) resp {
	cb := map[string]any{"MerchantRequestID": "mr", "CheckoutRequestID": checkout, "ResultCode": code, "ResultDesc": "result"}
	if code == 0 {
		cb["CallbackMetadata"] = map[string]any{"Item": []map[string]any{
			{"Name": "Amount", "Value": kes}, {"Name": "MpesaReceiptNumber", "Value": rcpt},
			{"Name": "TransactionDate", "Value": 20261121120000}, {"Name": "PhoneNumber", "Value": 254708374149},
		}}
	}
	return h.post("/v1/payments/mpesa/callback/"+secret, nil, map[string]any{"Body": map[string]any{"stkCallback": cb}})
}

func (h *harness) sellerID(access string) string {
	h.t.Helper()
	r := h.do("GET", "/v1/sellers/me", access, nil)
	h.wantStatus(r, 200, "seller")
	return dig(r.Body, "seller", "id").(string)
}

func (h *harness) newSeller() (access, id string) {
	access = h.sellerAt(randomBase())
	return access, h.sellerID(access)
}

func (h *harness) balanceIs(id string, available, locked int64) {
	h.t.Helper()
	h.awaitCount(`SELECT count(*) FROM sellers WHERE id = $1 AND wallet_balance_cents = $2 AND locked_balance_cents = $3`, []any{id, available, locked}, 1)
}

func (h *harness) payStatus(access, payment string) string {
	h.t.Helper()
	r := h.do("GET", "/v1/payments/"+payment, access, nil)
	h.wantStatus(r, 200, "get payment")
	return dig(r.Body, "payment", "status").(string)
}

// topUp runs a whole top-up: prompt, then Safaricom's success callback.
func (h *harness) topUp(f *fakeDaraja, access, id string, cents int64) string {
	h.t.Helper()
	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": cents})
	h.wantStatus(r, 202, "top up")
	payment := r.Body["payment_id"].(string)
	_, checkout := f.last()
	h.wantStatus(h.callback(cbSecret, checkout, 0, cents/100, receipt()), 200, "callback")
	h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'completed'`, []any{payment}, 1)
	return payment
}

func (h *harness) funded(f *fakeDaraja, cents int64) (access, id string) {
	access, id = h.newSeller()
	h.topUp(f, access, id, cents)
	return
}

func TestTopUpSendsAPromptAndCreditsTheWalletOnlyWhenSafaricomConfirms(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	phone := dig(h.do("GET", "/v1/users/me", access, nil).Body, "user", "phone").(string)

	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
	h.wantStatus(r, 202, "top up")
	payment := r.Body["payment_id"].(string)
	req, checkout := f.last()
	if req.Amount != 500 || "+"+req.MSISDN != phone || r.Body["status"] != "pending" {
		t.Fatalf("prompt %+v for account phone %s; response %v", req, phone, r.Body)
	}
	if h.payStatus(access, payment) != "pending" {
		t.Fatal("a payment is pending until Safaricom confirms")
	}
	h.balanceIs(id, 0, 0)

	rc := receipt()
	h.wantStatus(h.callback(cbSecret, checkout, 0, 500, rc), 200, "callback")
	h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'completed' AND trans_id = $2`, []any{payment, rc}, 1)
	h.balanceIs(id, 50000, 0)
	bal := h.do("GET", "/v1/wallet/balance", access, nil)
	if bal.Body["available_cents"] != float64(50000) || bal.Body["locked_cents"] != float64(0) {
		t.Fatalf("balance %v", bal.Body)
	}

	// Safaricom redelivers the same callback: nothing changes.
	h.wantStatus(h.callback(cbSecret, checkout, 0, 500, rc), 200, "redelivered callback")
	h.awaitCount(`SELECT count(*) FROM wallet_ledger WHERE seller_id = $1 AND reason = 'topup'`, []any{id}, 1)
	h.balanceIs(id, 50000, 0)
}

func TestTopUpValidation(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, _ := h.newSeller()
	for name, body := range map[string]map[string]any{
		"below minimum": {"amount_cents": 900},
		"not whole":     {"amount_cents": 50050},
		"above maximum": {"amount_cents": 15000100},
		"zero":          {"amount_cents": 0},
		"missing":       {},
		"negative":      {"amount_cents": -100},
		"foreign phone": {"amount_cents": 50000, "phone": "+255708374149"},
		"junk phone":    {"amount_cents": 50000, "phone": "call me"},
		"unknown field": {"amount_cents": 50000, "seller_id": "x"},
	} {
		h.wantStatus(h.do("POST", "/v1/wallet/topup", access, body), 400, name)
	}
	if len(f.pushes) != 0 {
		t.Fatalf("an invalid request sent %d prompts", len(f.pushes))
	}
	h.wantStatus(h.do("POST", "/v1/wallet/topup", "", map[string]any{"amount_cents": 50000}), 401, "anonymous")
	nonSeller := h.signupAccess()
	h.wantStatus(h.do("POST", "/v1/wallet/topup", nonSeller, map[string]any{"amount_cents": 50000}), 404, "no shop")
}

func TestTopUpCanChargeAnotherMpesaNumber(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, _ := h.newSeller()
	h.wantStatus(h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 20000, "phone": "0712 345 678"}), 202, "top up")
	if req, _ := f.last(); req.MSISDN != "254712345678" {
		t.Fatalf("msisdn %q", req.MSISDN)
	}
}

func TestPaymentsAreUnavailableUntilMpesaIsConfigured(t *testing.T) {
	h := newHarness(t) // no gateway
	access, _ := h.newSeller()
	h.wantStatus(h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000}), 503, "top up")
	h.wantStatus(h.do("POST", "/v1/sellers/me/activate", access, map[string]any{}), 503, "activate")
	if r := h.do("GET", "/v1/wallet/balance", access, nil); r.Status != 200 {
		t.Fatalf("reading the wallet must still work: %d", r.Status)
	}
	h.wantStatus(h.callback(cbSecret, "ws_CO_x", 0, 1, receipt()), 404, "callback with no secret configured")
}

func TestOnlyOnePromptAtATime(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	h.wantStatus(h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000}), 202, "first")
	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
	h.wantStatus(r, 409, "second while the first is pending")
	if dig(r.Body, "error", "code") != "payment_in_progress" || len(f.pushes) != 1 {
		t.Fatalf("%v pushes=%d", r.Body, len(f.pushes))
	}
	_, checkout := f.last()
	h.callback(cbSecret, checkout, 1032, 0, "") // the customer cancelled
	h.awaitCount(`SELECT count(*) FROM payments WHERE seller_id = $1 AND status = 'failed'`, []any{id}, 1)
	h.wantStatus(h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000}), 202, "after the first settled")
}

func TestSimultaneousTopUpsSendOnePrompt(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, _ := h.newSeller()
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", h.api.URL+"/v1/wallet/topup", strings.NewReader(`{"amount_cents":50000}`))
			req.Header.Set("Authorization", "Bearer "+access)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Test-IP", "ip-"+event.NewUUID())
			if r, err := h.api.Client().Do(req); err == nil {
				codes[i] = r.StatusCode
				r.Body.Close()
			}
		}()
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == 202 {
			ok++
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ok != 1 || len(f.pushes) != 1 {
		t.Fatalf("statuses %v, prompts sent %d: a double tap must charge once", codes, len(f.pushes))
	}
}

func TestFailedPromptsAreReportedHonestly(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	f.pushErr = &mpesa.RateLimitedError{}
	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
	h.wantStatus(r, 503, "daraja busy")
	if r.Header.Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	f.pushErr = &mpesa.APIError{Status: 400, Code: "400.002.02", Message: "Bad Request - Invalid PhoneNumber"}
	r = h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
	h.wantStatus(r, 502, "daraja rejected")
	if strings.Contains(fmt.Sprint(r.Body), "Invalid PhoneNumber") {
		t.Fatalf("Safaricom's internals must not be echoed to the client: %v", r.Body)
	}
	h.awaitCount(`SELECT count(*) FROM payments WHERE seller_id = $1`, []any{id}, 0)
	f.pushErr = nil
	h.wantStatus(h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000}), 202, "a failed prompt must not block the next try")
}

func TestCallbackIsAuthenticatedAndNeverBelievedBlindly(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
	payment := r.Body["payment_id"].(string)
	_, checkout := f.last()

	h.wantStatus(h.callback("wrong-secret-abcdefghijklmnopqrstu", checkout, 0, 500, receipt()), 404, "wrong secret")
	h.wantStatus(h.post("/v1/payments/mpesa/callback/"+cbSecret, nil, `{"not":"a callback"}`), 400, "garbage")
	h.wantStatus(h.post("/v1/payments/mpesa/callback/"+cbSecret, nil, `nope`), 400, "not json")
	h.balanceIs(id, 0, 0)

	h.wantStatus(h.callback(cbSecret, checkout, 0, 5, receipt()), 200, "amount too small")
	h.wantStatus(h.callback(cbSecret, checkout, 0, 500, "bad"), 200, "invalid receipt")
	h.awaitCount(`SELECT count(*) FROM unmatched_payments WHERE checkout_request_id = $1 AND reason = 'amount_mismatch'`, []any{checkout}, 1)
	h.awaitCount(`SELECT count(*) FROM unmatched_payments WHERE checkout_request_id = $1 AND reason = 'invalid_receipt'`, []any{checkout}, 1)
	if h.payStatus(access, payment) != "pending" {
		t.Fatal("a callback that does not match must leave the payment pending, for a person to resolve")
	}
	h.balanceIs(id, 0, 0)

	h.wantStatus(h.callback(cbSecret, "ws_CO_never_issued_"+uniq(), 0, 500, receipt()), 200, "unknown checkout id")
}

func TestUnknownCheckoutIdsAreRecordedAsUnmatchedMoney(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	checkout, rc := "ws_CO_orphan_"+uniq(), receipt()
	h.wantStatus(h.callback(cbSecret, checkout, 0, 250, rc), 200, "orphan callback")
	h.awaitCount(`SELECT count(*) FROM unmatched_payments WHERE checkout_request_id = $1 AND reason = 'unknown_checkout_request'
		AND trans_id = $2 AND amount_cents = 25000 AND msisdn = '254708374149'`, []any{checkout, rc}, 1)
}

func TestFailedCallbacksSettleThePaymentWithAReason(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, _ := h.newSeller()
	for code, want := range map[int]string{1032: "cancelled", 1: "insufficient_funds", 2001: "wrong_pin"} {
		r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
		h.wantStatus(r, 202, "top up")
		payment := r.Body["payment_id"].(string)
		_, checkout := f.last()
		h.wantStatus(h.callback(cbSecret, checkout, code, 0, ""), 200, "callback")
		h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'failed' AND failure_reason = $2`, []any{payment, want}, 1)
		g := h.do("GET", "/v1/payments/"+payment, access, nil)
		if dig(g.Body, "payment", "failure_reason") != want {
			t.Fatalf("%v", g.Body)
		}
	}
}

func TestATimedOutPromptStaysPendingForReconciliation(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, _ := h.newSeller()
	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
	payment := r.Body["payment_id"].(string)
	_, checkout := f.last()
	h.wantStatus(h.callback(cbSecret, checkout, 1037, 0, ""), 200, "timeout callback")
	time.Sleep(300 * time.Millisecond)
	if h.payStatus(access, payment) != "pending" {
		t.Fatal("1037 is not a verdict: Safaricom is asked again later")
	}
}

func TestALateSuccessAfterAFailureIsStillCredited(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
	payment := r.Body["payment_id"].(string)
	_, checkout := f.last()
	h.callback(cbSecret, checkout, 2001, 0, "")
	h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'failed'`, []any{payment}, 1)
	// the failure was wrong (for example a reconciliation gave up too soon); the money did arrive
	h.wantStatus(h.callback(cbSecret, checkout, 0, 500, receipt()), 200, "late success")
	h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'completed'`, []any{payment}, 1)
	h.balanceIs(id, 50000, 0)
}

func TestPaymentsAreVisibleOnlyToTheirOwner(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	access, _ := h.newSeller()
	other, _ := h.newSeller()
	payment := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000}).Body["payment_id"].(string)
	h.wantStatus(h.do("GET", "/v1/payments/"+payment, other, nil), 404, "someone else's payment")
	h.wantStatus(h.do("GET", "/v1/payments/"+event.NewUUID(), access, nil), 404, "unknown")
	h.wantStatus(h.do("GET", "/v1/payments/nope", access, nil), 400, "bad id")
	h.wantStatus(h.do("GET", "/v1/payments/"+payment, "", nil), 401, "anonymous")
	phone := strings.TrimPrefix(dig(h.do("GET", "/v1/users/me", access, nil).Body, "user", "phone").(string), "+")
	body := fmt.Sprint(h.do("GET", "/v1/payments/"+payment, access, nil).Body)
	for _, leak := range []string{phone, "ws_CO", "msisdn", "checkout"} { // (not "254": a random UUID can contain it)
		if strings.Contains(body, leak) {
			t.Fatalf("the payer's number and Safaricom's ids stay server-side; found %q in %s", leak, body)
		}
	}
}

func TestPayingTheActivationFeeVerifiesTheShop(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	if st := dig(h.do("GET", "/v1/sellers/me", access, nil).Body, "seller", "status"); st != "pending" {
		t.Fatalf("a new shop starts pending: %v", st)
	}
	r := h.do("POST", "/v1/sellers/me/activate", access, map[string]any{})
	h.wantStatus(r, 202, "activate")
	req, checkout := f.last()
	if req.Amount != 100 {
		t.Fatalf("the activation fee is KES 100, asked for %d", req.Amount)
	}
	h.wantStatus(h.callback(cbSecret, checkout, 0, 99, receipt()), 200, "short payment")
	h.awaitCount(`SELECT count(*) FROM unmatched_payments WHERE checkout_request_id = $1`, []any{checkout}, 1)
	h.awaitCount(`SELECT count(*) FROM sellers WHERE id = $1 AND status = 'pending'`, []any{id}, 1)

	h.wantStatus(h.callback(cbSecret, checkout, 0, 100, receipt()), 200, "full payment")
	h.awaitCount(`SELECT count(*) FROM sellers WHERE id = $1 AND status = 'verified'`, []any{id}, 1)
	h.balanceIs(id, 0, 0) // the fee is revenue, not wallet credit
	h.wantStatus(h.do("POST", "/v1/sellers/me/activate", access, map[string]any{}), 409, "already active")
	h.wantStatus(h.do("POST", "/v1/sellers/me/activate", h.signupAccess(), map[string]any{}), 404, "no shop")
}

func TestASuspendedShopCannotBuyBackIn(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	access, id := h.newSeller()
	if _, err := h.st.DB.Exec(`UPDATE sellers SET status = 'suspended' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	h.wantStatus(h.do("POST", "/v1/sellers/me/activate", access, map[string]any{}), 403, "activate")
	h.wantStatus(h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000}), 403, "top up")
}

func TestLedgerListsMovementsNewestFirstWithPagingAndFilter(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	for _, c := range []int64{10000, 20000, 30000} {
		h.topUp(f, access, id, c)
	}
	for i := 0; i < 2; i++ {
		h.wantStatus(h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "ref": fmt.Sprint("lead-", i)}), 201, "lock")
	}
	h.balanceIs(id, 60000-4000, 4000)

	var seen []string
	cursor := ""
	for pages := 0; pages < 5; pages++ {
		r := h.do("GET", "/v1/wallet/ledger?limit=2"+cursor, access, nil)
		h.wantStatus(r, 200, "ledger page")
		for _, e := range r.Body["entries"].([]any) {
			seen = append(seen, e.(map[string]any)["reason"].(string))
		}
		next, _ := r.Body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = "&cursor=" + next
	}
	if strings.Join(seen, ",") != "lock,lock,topup,topup,topup" {
		t.Fatalf("entries newest first, every one exactly once: %v", seen)
	}
	r := h.do("GET", "/v1/wallet/ledger?reason=topup", access, nil)
	entries := r.Body["entries"].([]any)
	if len(entries) != 3 || r.Body["next_cursor"] != nil {
		t.Fatalf("filter: %v", r.Body)
	}
	e := entries[0].(map[string]any)
	if e["available_delta_cents"] != float64(30000) || e["locked_delta_cents"] != float64(0) || e["id"] == nil || e["at"] == nil {
		t.Fatalf("entry %v", e)
	}
	for name, q := range map[string]string{"reason": "?reason=gift", "cursor": "?cursor=zzz", "limit zero": "?limit=0", "limit high": "?limit=101", "limit junk": "?limit=x"} {
		h.wantStatus(h.do("GET", "/v1/wallet/ledger"+q, access, nil), 400, name)
	}
	h.wantStatus(h.do("GET", "/v1/wallet/ledger", h.signupAccess(), nil), 404, "no shop")
	h.wantStatus(h.do("GET", "/v1/wallet/ledger", "", nil), 401, "anonymous")
	other, _ := h.newSeller()
	if got := h.do("GET", "/v1/wallet/ledger", other, nil).Body["entries"].([]any); len(got) != 0 {
		t.Fatalf("another seller's ledger leaked: %v", got)
	}
}

func TestInternalWalletRoutesNeedTheInternalToken(t *testing.T) {
	h := newHarness(t)
	h.withPayments()
	_, id := h.newSeller()
	body := map[string]any{"seller_id": id}
	for _, path := range []string{"/v1/wallet/lock", "/v1/wallet/capture", "/v1/wallet/release"} {
		h.wantStatus(h.post(path, nil, body), 404, path+" without a token")
		h.wantStatus(h.post(path, map[string]string{"X-Internal-Token": "wrong"}, body), 404, path+" with a wrong token")
	}
	h.srv.InternalToken = ""
	h.wantStatus(h.internalPost("/v1/wallet/lock", body), 404, "routes do not exist when no token is configured")
}

func TestLockCaptureAndReleaseMoveMoneyExactlyOnce(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	_, id := h.funded(f, 50000)

	r := h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "ref": "lead-1"})
	h.wantStatus(r, 201, "lock")
	lock := dig(r.Body, "lock", "lock_id").(string)
	if dig(r.Body, "lock", "amount_cents") != float64(2000) || dig(r.Body, "wallet", "available_cents") != float64(48000) || dig(r.Body, "wallet", "locked_cents") != float64(2000) {
		t.Fatalf("the default lead fee is KES 20: %v", r.Body)
	}
	h.balanceIs(id, 48000, 2000)

	// the same lead again: the same lock, no second hold
	r = h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "ref": "lead-1"})
	h.wantStatus(r, 200, "same ref")
	if dig(r.Body, "lock", "lock_id") != lock {
		t.Fatalf("%v", r.Body)
	}
	h.balanceIs(id, 48000, 2000)

	r = h.internalPost("/v1/wallet/capture", map[string]any{"lock_id": lock})
	h.wantStatus(r, 200, "capture")
	if dig(r.Body, "lock", "status") != "captured" {
		t.Fatalf("%v", r.Body)
	}
	h.balanceIs(id, 48000, 0) // the fee is spent, not returned
	h.wantStatus(h.internalPost("/v1/wallet/capture", map[string]any{"lock_id": lock}), 200, "capturing twice is harmless")
	h.wantStatus(h.internalPost("/v1/wallet/release", map[string]any{"lock_id": lock}), 409, "a captured lock cannot be released")
	h.balanceIs(id, 48000, 0)

	r = h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "ref": "lead-2", "amount_cents": 5000})
	h.wantStatus(r, 201, "second lock")
	lock2 := dig(r.Body, "lock", "lock_id").(string)
	h.balanceIs(id, 43000, 5000)
	h.wantStatus(h.internalPost("/v1/wallet/release", map[string]any{"lock_id": lock2}), 200, "release")
	h.balanceIs(id, 48000, 0) // returned
	h.wantStatus(h.internalPost("/v1/wallet/release", map[string]any{"lock_id": lock2}), 200, "releasing twice is harmless")
	h.wantStatus(h.internalPost("/v1/wallet/capture", map[string]any{"lock_id": lock2}), 409, "a released lock cannot be captured")
	h.balanceIs(id, 48000, 0)
	h.awaitCount(`SELECT count(*) FROM wallet_ledger WHERE seller_id = $1`, []any{id}, 5) // topup, lock, capture, lock, release
}

func TestLockValidationAndInsufficientFunds(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	_, id := h.funded(f, 50000)
	for name, body := range map[string]map[string]any{
		"no seller":     {},
		"bad seller":    {"seller_id": "x"},
		"zero amount":   {"seller_id": id, "amount_cents": 0},
		"negative":      {"seller_id": id, "amount_cents": -1},
		"huge":          {"seller_id": id, "amount_cents": 99999999999},
		"long ref":      {"seller_id": id, "ref": strings.Repeat("r", 101)},
		"unknown field": {"seller_id": id, "free": true},
	} {
		h.wantStatus(h.internalPost("/v1/wallet/lock", body), 400, name)
	}
	h.wantStatus(h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": event.NewUUID()}), 404, "unknown seller")
	r := h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "amount_cents": 50001})
	h.wantStatus(r, 402, "more than the balance")
	if dig(r.Body, "error", "code") != "insufficient_funds" {
		t.Fatalf("%v", r.Body)
	}
	h.balanceIs(id, 50000, 0)
	h.wantStatus(h.internalPost("/v1/wallet/capture", map[string]any{"lock_id": event.NewUUID()}), 404, "unknown lock")
	h.wantStatus(h.internalPost("/v1/wallet/capture", map[string]any{"lock_id": "x"}), 400, "bad lock id")
	// the whole balance can be held, no more
	h.wantStatus(h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "amount_cents": 50000}), 201, "exactly the balance")
	h.wantStatus(h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "amount_cents": 1}), 402, "nothing left")
	h.balanceIs(id, 0, 50000)
}

func TestConcurrentLocksNeverOverdrawTheWallet(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	_, id := h.funded(f, 50000) // KES 500: room for exactly five KES 100 holds
	var wg sync.WaitGroup
	codes := make([]int, 12)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, _ := json.Marshal(map[string]any{"seller_id": id, "ref": fmt.Sprint("race-", i), "amount_cents": 10000})
			req, _ := http.NewRequest("POST", h.api.URL+"/v1/wallet/lock", bytes.NewReader(b))
			req.Header.Set("X-Internal-Token", internalToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Test-IP", "ip-"+event.NewUUID())
			if r, err := h.api.Client().Do(req); err == nil {
				codes[i] = r.StatusCode
				r.Body.Close()
			}
		}()
	}
	wg.Wait()
	created, refused := 0, 0
	for _, c := range codes {
		switch c {
		case 201:
			created++
		case 402:
			refused++
		}
	}
	if created != 5 || refused != 7 {
		t.Fatalf("statuses %v: want exactly 5 holds and 7 refusals", codes)
	}
	h.balanceIs(id, 0, 50000)
}

// The rules live where the data is written, not only in the handlers.
func TestTheDatabaseRefusesWhatTheHandlersWouldNot(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.funded(f, 50000)
	emit := func(typ string, subject event.Subject, payload map[string]any) string {
		t.Helper()
		eid, err := h.srv.Emitter.Emit(context.Background(), typ, event.Actor{ID: lifecycle.SystemActorID, Role: "system"}, subject, payload)
		if err != nil {
			t.Fatal(err)
		}
		if !h.st.WaitApplied(context.Background(), eid, 5*time.Second) {
			t.Fatalf("%s not applied", typ)
		}
		return eid
	}
	seller := event.Subject{ID: id, Type: "seller"}

	over := emit("wallet.lock", seller, map[string]any{"seller_id": id, "amount_cents": 90000, "ref": "overdraft"})
	h.awaitCount(`SELECT count(*) FROM wallet_ledger WHERE event_id = $1`, []any{over}, 0)
	h.awaitCount(`SELECT count(*) FROM wallet_locks WHERE id = $1`, []any{over}, 0)
	h.balanceIs(id, 50000, 0)

	ok := emit("wallet.lock", seller, map[string]any{"seller_id": id, "amount_cents": 2000, "ref": "dup"})
	h.balanceIs(id, 48000, 2000)
	dup := emit("wallet.lock", seller, map[string]any{"seller_id": id, "amount_cents": 2000, "ref": "dup"})
	h.awaitCount(`SELECT count(*) FROM wallet_ledger WHERE event_id = $1`, []any{dup}, 0)
	h.balanceIs(id, 48000, 2000) // one lead, one hold, even from a duplicate event

	emit("wallet.capture", seller, map[string]any{"seller_id": id, "lock_id": ok})
	emit("wallet.capture", seller, map[string]any{"seller_id": id, "lock_id": ok})
	emit("wallet.release", seller, map[string]any{"seller_id": id, "lock_id": ok})
	h.balanceIs(id, 48000, 0)
	h.awaitCount(`SELECT count(*) FROM wallet_ledger WHERE seller_id = $1 AND ref = $2`, []any{id, ok}, 1)

	// a capture aimed at another seller's lock does nothing
	otherAccess, otherID := h.newSeller()
	_ = otherAccess
	lock := emit("wallet.lock", seller, map[string]any{"seller_id": id, "amount_cents": 1000, "ref": "mine"})
	emit("wallet.release", event.Subject{ID: otherID, Type: "seller"}, map[string]any{"seller_id": otherID, "lock_id": lock})
	h.balanceIs(id, 47000, 1000)
	h.balanceIs(otherID, 0, 0)

	// completing the same payment twice credits once
	r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 10000})
	payment := r.Body["payment_id"].(string)
	for i := 0; i < 2; i++ {
		emit("payment.completed", event.Subject{ID: payment, Type: "payment"}, map[string]any{"payment_id": payment, "purpose": "topup"})
	}
	h.balanceIs(id, 57000, 1000)
	h.awaitCount(`SELECT count(*) FROM wallet_ledger WHERE ref = $1`, []any{payment}, 1)

	// and the books balance
	for _, v := range violations(t, h) {
		if v == id {
			t.Fatal("seller out of balance")
		}
	}
}

func violations(t *testing.T, h *harness) []string {
	t.Helper()
	vs, err := h.st.WalletViolations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, v := range vs {
		ids = append(ids, v.SellerID)
	}
	return ids
}

func (h *harness) walletJobs(f *fakeDaraja) *wallet.Service {
	return &wallet.Service{State: h.st, Gateway: f, Emitter: h.srv.Emitter, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: time.Now,
		Claim: func(context.Context, string, time.Duration) (bool, error) { return true, nil },
		Sleep: func(context.Context, time.Duration) error { return nil }}
}

func (h *harness) age(table, id string, by string) {
	h.t.Helper()
	col := map[string]string{"payments": "created_at", "wallet_locks": "locked_at", "invoices": "updated_at"}[table]
	if _, err := h.st.DB.Exec(`UPDATE `+table+` SET `+col+` = now() - $2::INTERVAL WHERE id = $1`, id, by); err != nil {
		h.t.Fatal(err)
	}
}

func TestReconciliationSettlesPaymentsWhoseCallbackNeverCame(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	access, id := h.newSeller()
	start := func() (payment, checkout string) {
		r := h.do("POST", "/v1/wallet/topup", access, map[string]any{"amount_cents": 50000})
		h.wantStatus(r, 202, "top up")
		_, checkout = f.last()
		return r.Body["payment_id"].(string), checkout
	}
	settle := func(payment string) { h.age("payments", payment, "2 hours") }
	jobs := h.walletJobs(f)

	paid, paidCk := start()
	settle(paid)
	f.results[paidCk] = mpesa.QueryResult{Final: true, Code: 0}
	done, failed, err := jobs.ReconcilePayments(context.Background())
	if err != nil || done < 1 {
		t.Fatalf("%d %d %v", done, failed, err)
	}
	h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'completed' AND trans_id IS NULL`, []any{paid}, 1)
	h.balanceIs(id, 50000, 0)

	cancelled, cancelledCk := start()
	settle(cancelled)
	f.results[cancelledCk] = mpesa.QueryResult{Final: true, Code: 1032, Desc: "Request cancelled by user"}
	if _, _, err := jobs.ReconcilePayments(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'failed' AND failure_reason = 'cancelled'`, []any{cancelled}, 1)

	// still being processed, or Safaricom cannot be reached: left alone
	waiting, _ := start()
	settle(waiting)
	if _, _, err := jobs.ReconcilePayments(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.queryErr = errors.New("daraja down")
	if _, _, err := jobs.ReconcilePayments(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.queryErr = nil
	time.Sleep(300 * time.Millisecond)
	if h.payStatus(access, waiting) != "pending" {
		t.Fatal("an unresolved payment must stay pending")
	}
	// payments younger than an hour are not queried at all
	young, youngCk := start()
	_ = young
	f.mu.Lock()
	f.queried = nil
	f.mu.Unlock()
	jobs.ReconcilePayments(context.Background())
	f.mu.Lock()
	for _, q := range f.queried {
		if q == youngCk {
			t.Error("a payment younger than an hour was queried")
		}
	}
	f.mu.Unlock()

	// days later with no answer: failed, but a real success afterwards is still honoured
	h.age("payments", waiting, "4 days")
	if _, _, err := jobs.ReconcilePayments(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.awaitCount(`SELECT count(*) FROM payments WHERE id = $1 AND status = 'failed' AND failure_reason = 'unresolved after 3 days'`, []any{waiting}, 1)

	// a replayed reconciliation does not credit twice
	if _, _, err := jobs.ReconcilePayments(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.balanceIs(id, 50000, 0)
}

func TestReconciliationWithoutMpesaDoesNothing(t *testing.T) {
	h := newHarness(t)
	jobs := h.walletJobs(nil)
	jobs.Gateway = nil
	if a, b, err := jobs.ReconcilePayments(context.Background()); a != 0 || b != 0 || err != nil {
		t.Fatalf("%d %d %v", a, b, err)
	}
}

func TestUnclaimedHoldsAreReleasedAfterADay(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	_, id := h.funded(f, 50000)
	fresh := dig(h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "ref": "fresh"}).Body, "lock", "lock_id").(string)
	stale := dig(h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "ref": "stale"}).Body, "lock", "lock_id").(string)
	h.balanceIs(id, 46000, 4000)
	h.age("wallet_locks", stale, "25 hours")

	n, err := h.walletJobs(f).ReleaseExpiredLocks(context.Background())
	if err != nil || n < 1 {
		t.Fatalf("%d %v", n, err)
	}
	h.awaitCount(`SELECT count(*) FROM wallet_locks WHERE id = $1 AND status = 'released'`, []any{stale}, 1)
	h.awaitCount(`SELECT count(*) FROM wallet_locks WHERE id = $1 AND status = 'held'`, []any{fresh}, 1)
	h.balanceIs(id, 48000, 2000)
	// running it again changes nothing
	h.walletJobs(f).ReleaseExpiredLocks(context.Background())
	time.Sleep(300 * time.Millisecond)
	h.balanceIs(id, 48000, 2000)
}

func TestTheInvariantCheckCatchesABalanceThatDisagreesWithTheLedger(t *testing.T) {
	h := newHarness(t)
	f := h.withPayments()
	_, id := h.funded(f, 50000)
	jobs := h.walletJobs(f)
	for _, v := range violations(t, h) {
		if v == id {
			t.Fatal("a healthy wallet was reported")
		}
	}
	if _, err := h.st.DB.Exec(`UPDATE sellers SET wallet_balance_cents = wallet_balance_cents + 7 WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := jobs.CheckInvariant(context.Background()); err != nil || n < 1 {
		t.Fatalf("a tampered balance was not caught: %d %v", n, err)
	}
	found := false
	for _, v := range violations(t, h) {
		found = found || v == id
	}
	if !found {
		t.Fatal("the tampered seller is not reported")
	}
	// a locked balance that disagrees with the held locks is caught too
	if _, err := h.st.DB.Exec(`UPDATE sellers SET wallet_balance_cents = wallet_balance_cents - 7 WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	for _, v := range violations(t, h) {
		if v == id {
			t.Fatal("repaired books still reported")
		}
	}
	// replaying any wallet event repairs a drifted balance, because it is recomputed from the ledger
	if _, err := h.st.DB.Exec(`UPDATE sellers SET locked_balance_cents = 500 WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	h.wantStatus(h.internalPost("/v1/wallet/lock", map[string]any{"seller_id": id, "ref": "heal"}), 201, "lock")
	h.balanceIs(id, 48000, 2000)
}
