package api

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/mpesa"
	"github.com/dericbi/sokofiti/backend/internal/phone"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// PaymentGateway is the part of Daraja the API uses. A nil gateway means payments are not configured.
type PaymentGateway interface {
	STKPush(ctx context.Context, r mpesa.STKRequest) (mpesa.STKResponse, error)
	STKQuery(ctx context.Context, checkoutRequestID string) (mpesa.QueryResult, error)
}

const (
	pushTimeout         = 10 * time.Second
	paymentPrompt       = 3 * time.Minute // an STK prompt stays on the phone this long; do not send another meanwhile
	paymentsPerWindow   = 6
	paymentWindow       = 10 * time.Minute
	walletLockTTL       = 5 * time.Second
	walletLockWait      = 3 * time.Second
	callbackLookupTries = 4
	callbackLookupGap   = 400 * time.Millisecond
	ledgerPageSize      = 50
	ledgerPageMax       = 100
)

var ledgerReasons = map[string]bool{"topup": true, "lock": true, "capture": true, "release": true, "refund": true, "boost_purchase": true}

func (s *Server) systemActor() event.Actor {
	return event.Actor{ID: lifecycle.SystemActorID, Role: "system"}
}

// sellerOf loads the caller's shop or answers for them.
func (s *Server) sellerOf(w http.ResponseWriter, r *http.Request, p principal) (store.Seller, bool) {
	sel, err := s.Store.SellerByUser(r.Context(), p.UserID)
	switch {
	case errors.Is(err, materialize.ErrNotFound):
		notFound(w, "you have not registered a shop")
		return store.Seller{}, false
	case err != nil:
		internalErr(w)
		return store.Seller{}, false
	}
	return sel, true
}

// GET /v1/wallet/balance
func (s *Server) walletBalance(w http.ResponseWriter, r *http.Request, p principal) {
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	bal, err := s.Store.SellerWallet(r.Context(), sel.ID)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, bal)
}

// GET /v1/wallet/ledger?cursor=&reason=&limit=
func (s *Server) walletLedger(w http.ResponseWriter, r *http.Request, p principal) {
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	q := r.URL.Query()
	reason := q.Get("reason")
	if reason != "" && !ledgerReasons[reason] {
		badRequest(w, "reason must be topup, lock, capture, release, refund or boost_purchase")
		return
	}
	limit := ledgerPageSize
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > ledgerPageMax {
			badRequest(w, "limit must be 1-"+strconv.Itoa(ledgerPageMax))
			return
		}
		limit = n
	}
	var afterAt *time.Time
	var afterID string
	if c := q.Get("cursor"); c != "" {
		at, id, ok := decodeLedgerCursor(c)
		if !ok {
			badRequest(w, "invalid cursor")
			return
		}
		afterAt, afterID = &at, id
	}
	rows, err := s.Store.LedgerPage(r.Context(), sel.ID, reason, afterAt, afterID, limit+1)
	if err != nil {
		s.Log.Error("ledger", "err", err)
		internalErr(w)
		return
	}
	resp := map[string]any{}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		resp["next_cursor"] = encodeLedgerCursor(last.At, last.ID)
	}
	resp["entries"] = rows
	writeJSON(w, http.StatusOK, resp)
}

func encodeLedgerCursor(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func decodeLedgerCursor(c string) (time.Time, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", false
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	at, err := time.Parse(time.RFC3339Nano, ts)
	if !ok || err != nil || !uuidRe.MatchString(id) {
		return time.Time{}, "", false
	}
	return at, id, true
}

// POST /v1/wallet/topup {amount_cents, phone?} — starts an M-Pesa STK Push; the wallet is credited when
// Safaricom confirms payment, not before.
func (s *Server) walletTopup(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		AmountCents int64  `json:"amount_cents"`
		Phone       string `json:"phone"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.AmountCents < materialize.MinTopupCents || in.AmountCents > materialize.MaxTopupCents || in.AmountCents%100 != 0 {
		badRequest(w, fmt.Sprintf("amount_cents must be whole shillings between %d and %d", materialize.MinTopupCents, materialize.MaxTopupCents))
		return
	}
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	if sel.Status == "suspended" {
		writeErr(w, http.StatusForbidden, "seller_suspended", "your shop is suspended")
		return
	}
	s.startPayment(w, r, p, sel, "topup", in.AmountCents, in.Phone, "SokoFiti", "Wallet top-up")
}

// POST /v1/sellers/me/activate {phone?} — pays the one-off activation fee that verifies the shop.
func (s *Server) activateSeller(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		Phone string `json:"phone"`
	}
	if !decode(w, r, &in) {
		return
	}
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	switch sel.Status {
	case "verified":
		conflict(w, "your shop is already active")
		return
	case "suspended":
		writeErr(w, http.StatusForbidden, "seller_suspended", "your shop is suspended")
		return
	}
	s.startPayment(w, r, p, sel, "activation", s.ActivationFeeCents, in.Phone, "SokoFiti", "Shop activation")
}

// startPayment sends the customer an STK prompt and records the pending payment. Daraja has no
// idempotency key, so a second prompt is prevented here: a short lock stops two simultaneous requests
// and an unsettled payment blocks another for as long as its prompt could still be on the phone.
func (s *Server) startPayment(w http.ResponseWriter, r *http.Request, p principal, sel store.Seller, purpose string, amountCents int64, phoneOverride, ref, desc string) {
	if s.Pay == nil {
		writeErr(w, http.StatusServiceUnavailable, "payments_unavailable", "payments are not available right now")
		return
	}
	msisdn, msg := s.payerNumber(r.Context(), p.UserID, phoneOverride)
	if msg != "" {
		badRequest(w, msg)
		return
	}
	if allowed, retry, err := s.Limiter.Allow(r.Context(), "pay:"+sel.ID, paymentsPerWindow, paymentWindow); err != nil {
		unavailable(w, "temporarily unavailable")
		return
	} else if !allowed {
		rateLimited(w, retry)
		return
	}
	got, err := s.Redis.SetNX(r.Context(), "payinit:"+sel.ID, 1, 30*time.Second).Result()
	if err != nil {
		unavailable(w, "temporarily unavailable")
		return
	}
	if !got {
		writeErr(w, http.StatusConflict, "payment_in_progress", "a payment is already being started; check your phone")
		return
	}
	// Held only while this request decides and sends the prompt; afterwards the pending payment itself blocks a second one.
	defer s.Redis.Del(context.WithoutCancel(r.Context()), "payinit:"+sel.ID)
	if pending, err := s.Store.HasRecentPendingPayment(r.Context(), sel.ID, purpose, s.Now().Add(-paymentPrompt)); err != nil {
		internalErr(w)
		return
	} else if pending {
		writeErr(w, http.StatusConflict, "payment_in_progress", "a payment prompt was just sent to your phone; complete or cancel it first")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), pushTimeout)
	defer cancel()
	res, err := s.Pay.STKPush(ctx, mpesa.STKRequest{Amount: int(amountCents / 100), MSISDN: msisdn, Reference: ref, Description: desc})
	if err != nil {
		var rl *mpesa.RateLimitedError
		if errors.As(err, &rl) {
			w.Header().Set("Retry-After", "30")
			writeErr(w, http.StatusServiceUnavailable, "payments_busy", "M-Pesa is busy; try again in a minute")
			return
		}
		s.Log.Error("stk push", "seller", sel.ID, "err", err)
		writeErr(w, http.StatusBadGateway, "payment_not_started", "M-Pesa could not start the payment; check the phone number and try again")
		return
	}
	paymentID := event.NewUUID()
	eventID, err := s.Emitter.Emit(r.Context(), "payment.initiated", s.actor(p, "seller"), event.Subject{ID: paymentID, Type: "payment"}, map[string]any{
		"payment_id": paymentID, "seller_id": sel.ID, "purpose": purpose, "amount_cents": amountCents, "msisdn": msisdn,
		"checkout_request_id": res.CheckoutRequestID, "merchant_request_id": res.MerchantRequestID,
	})
	if err != nil {
		// The prompt is out. If the customer pays, the callback finds no payment and is recorded as unmatched.
		s.Log.Error("payment prompt sent but not recorded", "seller", sel.ID, "checkout", res.CheckoutRequestID, "err", err)
		unavailable(w, "we could not record the payment; if you are asked to pay, wait a few minutes and check your balance")
		return
	}
	if !s.Store.Applied(r.Context(), eventID) {
		// not an error: the id is returned and the payment can be polled
		s.Log.Warn("payment not yet applied", "payment", paymentID)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"payment_id": paymentID, "status": "pending",
		"message": "Check your phone and enter your M-Pesa PIN to complete the payment."})
}

// payerNumber is the number to charge: the one given, else the account's own. It returns 254XXXXXXXXX.
func (s *Server) payerNumber(ctx context.Context, userID, override string) (string, string) {
	number := override
	if number == "" {
		u, err := s.Store.UserByID(ctx, userID)
		if err != nil || u.Phone == "" {
			return "", "add a phone number to your account or send the M-Pesa number in phone"
		}
		number = u.Phone
	}
	e164, err := phone.Normalize(number)
	if err != nil || !strings.HasPrefix(e164, "+254") {
		return "", "phone must be a Kenyan M-Pesa number"
	}
	return strings.TrimPrefix(e164, "+"), ""
}

// GET /v1/payments/{id} — the shop owner polls this while the customer is on the M-Pesa prompt.
func (s *Server) getPayment(w http.ResponseWriter, r *http.Request, p principal) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		badRequest(w, "invalid payment id")
		return
	}
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	pay, err := s.Store.PaymentByID(r.Context(), id)
	if errors.Is(err, materialize.ErrNotFound) || (err == nil && pay.SellerID != sel.ID) {
		notFound(w, "payment not found")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"payment": pay})
}

type stkCallback struct {
	CheckoutRequestID string
	ResultCode        int
	ResultDesc        string
	Amount            *float64
	Receipt           string
	MSISDN            string
}

// parseSTKCallback reads Safaricom's STK Push result. Values in CallbackMetadata arrive as numbers or
// strings depending on the field, so they are read loosely and validated by the caller.
func parseSTKCallback(raw []byte) (stkCallback, bool) {
	var in struct {
		Body struct {
			Callback struct {
				CheckoutRequestID string          `json:"CheckoutRequestID"`
				ResultCode        json.RawMessage `json:"ResultCode"`
				ResultDesc        string          `json:"ResultDesc"`
				Metadata          struct {
					Items []struct {
						Name  string          `json:"Name"`
						Value json.RawMessage `json:"Value"`
					} `json:"Item"`
				} `json:"CallbackMetadata"`
			} `json:"stkCallback"`
		} `json:"Body"`
	}
	if json.Unmarshal(raw, &in) != nil || in.Body.Callback.CheckoutRequestID == "" {
		return stkCallback{}, false
	}
	cb := in.Body.Callback
	code, ok := looseInt(cb.ResultCode)
	if !ok {
		return stkCallback{}, false
	}
	out := stkCallback{CheckoutRequestID: cb.CheckoutRequestID, ResultCode: int(code), ResultDesc: cb.ResultDesc}
	for _, it := range cb.Metadata.Items {
		switch it.Name {
		case "Amount":
			var f float64
			if json.Unmarshal(it.Value, &f) == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				out.Amount = &f
			}
		case "MpesaReceiptNumber":
			_ = json.Unmarshal(it.Value, &out.Receipt)
		case "PhoneNumber":
			if n, ok := looseInt(it.Value); ok {
				out.MSISDN = strconv.FormatInt(n, 10)
			}
		}
	}
	return out, true
}

func looseInt(raw json.RawMessage) (int64, bool) {
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// secretEqual compares a presented secret with the configured one in constant time.
func secretEqual(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func ack(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{"ResultCode": 0, "ResultDesc": "Accepted"})
}

// POST /v1/payments/mpesa/callback/{token} — Safaricom's result for an STK Push. The callback carries no
// credentials, so the URL carries a secret; and even then nothing is believed that does not match a
// payment we started (checkout id, amount). Duplicates are harmless: a settled payment is ignored.
func (s *Server) mpesaCallback(w http.ResponseWriter, r *http.Request) {
	if s.CallbackSecret == "" || !secretEqual(r.PathValue("token"), s.CallbackSecret) {
		notFound(w, "not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		badRequest(w, "invalid callback")
		return
	}
	cb, ok := parseSTKCallback(raw)
	if !ok {
		badRequest(w, "invalid callback")
		return
	}
	ctx := r.Context()
	var pay store.Payment
	var err error
	for i := 0; i < callbackLookupTries; i++ { // the payment may still be being recorded by the request that sent the prompt
		if pay, err = s.Store.PaymentByCheckout(ctx, cb.CheckoutRequestID); !errors.Is(err, materialize.ErrNotFound) {
			break
		}
		time.Sleep(callbackLookupGap)
	}
	if errors.Is(err, materialize.ErrNotFound) {
		s.unmatched(ctx, w, cb, "unknown_checkout_request")
		return
	}
	if err != nil {
		s.Log.Error("callback lookup", "err", err)
		internalErr(w)
		return
	}
	if pay.Status == "completed" || (pay.Status == "failed" && cb.ResultCode != 0) {
		ack(w) // a duplicate, or a failure for something already failed
		return
	}

	subject := event.Subject{ID: pay.ID, Type: "payment"}
	if cb.ResultCode == 0 {
		switch {
		case cb.Amount == nil || int64(math.Round(*cb.Amount*100)) != pay.AmountCents:
			s.unmatched(ctx, w, cb, "amount_mismatch")
			return
		case !materialize.ValidReceipt(cb.Receipt):
			s.unmatched(ctx, w, cb, "invalid_receipt")
			return
		}
		if _, err := s.Emitter.Emit(ctx, "payment.completed", s.systemActor(), subject, map[string]any{
			"payment_id": pay.ID, "purpose": pay.Purpose, "trans_id": cb.Receipt},
			event.WithID(event.DeterministicID("payment.completed", pay.ID, cb.Receipt))); err != nil { // a redelivered callback is the same event
			s.Log.Error("emit payment.completed", "payment", pay.ID, "err", err)
			unavailable(w, "try again")
			return
		}
		ack(w)
		return
	}
	if cb.ResultCode == 1037 { // the prompt timed out; ask Safaricom later rather than guess
		ack(w)
		return
	}
	if _, err := s.Emitter.Emit(ctx, "payment.failed", s.systemActor(), subject, map[string]any{
		"payment_id": pay.ID, "reason": mpesa.FailureReason(cb.ResultCode, cb.ResultDesc), "result_code": cb.ResultCode},
		event.WithID(event.DeterministicID("payment.failed", pay.ID, fmt.Sprint(cb.ResultCode)))); err != nil {
		s.Log.Error("emit payment.failed", "payment", pay.ID, "err", err)
		unavailable(w, "try again")
		return
	}
	ack(w)
}

// unmatched records a callback that cannot be attached to a payment, because money may have moved, and
// still answers Safaricom with success so it does not keep retrying.
func (s *Server) unmatched(ctx context.Context, w http.ResponseWriter, cb stkCallback, reason string) {
	payload := map[string]any{"checkout_request_id": cb.CheckoutRequestID, "reason": reason, "result_code": cb.ResultCode}
	if cb.Receipt != "" && len(cb.Receipt) <= 20 {
		payload["trans_id"] = cb.Receipt
	}
	if cb.Amount != nil {
		payload["amount_cents"] = int64(math.Round(*cb.Amount * 100))
	}
	if len(cb.MSISDN) <= 20 {
		payload["msisdn"] = cb.MSISDN
	}
	s.Log.Error("unmatched m-pesa callback", "reason", reason, "checkout", cb.CheckoutRequestID, "result", cb.ResultCode)
	if _, err := s.Emitter.Emit(ctx, "payment.unmatched", s.systemActor(),
		event.Subject{ID: event.DeterministicID("checkout", cb.CheckoutRequestID), Type: "checkout"}, payload,
		event.WithID(event.DeterministicID("payment.unmatched", cb.CheckoutRequestID, reason, cb.Receipt))); err != nil {
		s.Log.Error("emit payment.unmatched", "checkout", cb.CheckoutRequestID, "err", err)
		unavailable(w, "try again")
		return
	}
	ack(w)
}

// ---- internal wallet operations (spec 1.10), called by the lead flow and the timeout job ----

// internal admits only callers that hold INTERNAL_API_TOKEN; without one configured the routes do not exist.
func (s *Server) internal(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.InternalToken == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Internal-Token")), []byte(s.InternalToken)) != 1 {
			notFound(w, "not found")
			return
		}
		next(w, r)
	}
}

var errWalletBusy = errors.New("wallet busy")

var releaseLock = redis.NewScript(`if redis.call('get', KEYS[1]) == ARGV[1] then return redis.call('del', KEYS[1]) end return 0`)

// withWalletLock serialises wallet decisions per seller (spec: wallet_lock:{seller_id}, 5 s TTL).
func (s *Server) withWalletLock(ctx context.Context, sellerID string, fn func() error) error {
	key, token := "wallet_lock:"+sellerID, event.NewUUID()
	deadline := time.Now().Add(walletLockWait)
	for {
		ok, err := s.Redis.SetNX(ctx, key, token, walletLockTTL).Result()
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			return errWalletBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer releaseLock.Run(context.WithoutCancel(ctx), s.Redis, []string{key}, token)
	return fn()
}

func walletBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeErr(w, http.StatusServiceUnavailable, "wallet_busy", "try again in a moment")
}

func lockResponse(l store.Lock, w store.Wallet) map[string]any {
	return map[string]any{"lock": l, "wallet": w}
}

// POST /v1/wallet/lock {seller_id, ref?, amount_cents?} — hold a lead fee. With a ref the call is
// idempotent: the same lead never holds the fee twice.
func (s *Server) walletLockFee(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SellerID    string `json:"seller_id"`
		Ref         string `json:"ref"`
		AmountCents *int64 `json:"amount_cents"`
	}
	if !decode(w, r, &in) {
		return
	}
	amount := s.LeadFeeCents
	if in.AmountCents != nil {
		amount = *in.AmountCents
	}
	if !uuidRe.MatchString(in.SellerID) || amount <= 0 || amount > materialize.MaxTopupCents || len(in.Ref) > 100 {
		badRequest(w, "seller_id, a positive amount_cents and a ref of at most 100 characters are required")
		return
	}
	ctx := r.Context()
	if _, err := s.Store.SellerWallet(ctx, in.SellerID); errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "seller not found")
		return
	} else if err != nil {
		internalErr(w)
		return
	}
	if in.Ref != "" {
		if l, err := s.Store.LockByRef(ctx, in.SellerID, in.Ref); err == nil {
			bal, _ := s.Store.SellerWallet(ctx, in.SellerID)
			writeJSON(w, http.StatusOK, lockResponse(l, bal))
			return
		}
	}
	var lock store.Lock
	var bal store.Wallet
	insufficient := false
	err := s.withWalletLock(ctx, in.SellerID, func() error {
		var err error
		if bal, err = s.Store.SellerWallet(ctx, in.SellerID); err != nil {
			return err
		}
		if bal.AvailableCents < amount {
			insufficient = true
			return nil
		}
		id, err := s.Emitter.Emit(ctx, "wallet.lock", s.systemActor(), event.Subject{ID: in.SellerID, Type: "seller"},
			map[string]any{"seller_id": in.SellerID, "amount_cents": amount, "ref": in.Ref})
		if err != nil {
			return err
		}
		if !s.Store.Applied(ctx, id) {
			return errors.New("wallet.lock not applied in time")
		}
		if lock, err = s.Store.LockByID(ctx, id); errors.Is(err, materialize.ErrNotFound) {
			insufficient = true // the database refused it (funds spent in between, or a duplicate ref)
			return nil
		} else if err != nil {
			return err
		}
		bal, err = s.Store.SellerWallet(ctx, in.SellerID)
		return err
	})
	switch {
	case errors.Is(err, errWalletBusy):
		walletBusy(w)
	case err != nil:
		s.Log.Error("wallet lock", "seller", in.SellerID, "err", err)
		unavailable(w, "could not lock funds right now")
	case insufficient:
		writeErr(w, http.StatusPaymentRequired, "insufficient_funds", "the seller's available balance does not cover the fee")
	default:
		writeJSON(w, http.StatusCreated, lockResponse(lock, bal))
	}
}

// POST /v1/wallet/capture {lock_id} — the deal completed: make the debit permanent.
func (s *Server) walletCapture(w http.ResponseWriter, r *http.Request) { s.settleLock(w, r, "capture") }

// POST /v1/wallet/release {lock_id} — no deal: return the held fee.
func (s *Server) walletRelease(w http.ResponseWriter, r *http.Request) { s.settleLock(w, r, "release") }

func (s *Server) settleLock(w http.ResponseWriter, r *http.Request, kind string) {
	var in struct {
		LockID string `json:"lock_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !uuidRe.MatchString(in.LockID) {
		badRequest(w, "lock_id is required")
		return
	}
	ctx := r.Context()
	lock, err := s.Store.LockByID(ctx, in.LockID)
	if errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "lock not found")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	target := map[string]string{"capture": "captured", "release": "released"}[kind]
	respond := func(l store.Lock) {
		bal, _ := s.Store.SellerWallet(ctx, l.SellerID)
		writeJSON(w, http.StatusOK, lockResponse(l, bal))
	}
	switch lock.Status {
	case target:
		respond(lock) // already done: repeating the call is safe
		return
	case "held":
	default:
		conflict(w, "this lock was already "+lock.Status)
		return
	}
	err = s.withWalletLock(ctx, lock.SellerID, func() error {
		id, err := s.Emitter.Emit(ctx, "wallet."+kind, s.systemActor(), event.Subject{ID: lock.SellerID, Type: "seller"},
			map[string]any{"seller_id": lock.SellerID, "lock_id": lock.ID})
		if err != nil {
			return err
		}
		if !s.Store.Applied(ctx, id) {
			return errors.New("wallet." + kind + " not applied in time")
		}
		lock, err = s.Store.LockByID(ctx, lock.ID)
		return err
	})
	switch {
	case errors.Is(err, errWalletBusy):
		walletBusy(w)
	case err != nil:
		s.Log.Error("wallet "+kind, "lock", in.LockID, "err", err)
		unavailable(w, "could not settle right now")
	case lock.Status != target:
		conflict(w, "this lock was already "+lock.Status)
	default:
		respond(lock)
	}
}
