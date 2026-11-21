package materialize

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

// Money limits, in cents. Daraja takes whole shillings, so every STK amount is a multiple of 100.
const (
	MinTopupCents = 10 * 100
	MaxTopupCents = 150_000 * 100
)

var (
	msisdnRe   = regexp.MustCompile(`^254[17][0-9]{8}$`)
	checkoutRe = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,64}$`)
	receiptRe  = regexp.MustCompile(`^[A-Z0-9]{8,12}$`)
)

// ValidReceipt reports whether s looks like an M-Pesa receipt number (e.g. RKTQDM7W6S).
func ValidReceipt(s string) bool { return receiptRe.MatchString(s) }

// recomputeBalances is the only statement that writes the balance columns. It derives both from the
// ledger, so replaying any event, in any order, can never leave them out of step with it.
const recomputeBalances = `UPDATE sellers SET
		wallet_balance_cents = COALESCE((SELECT sum(available_delta) FROM wallet_ledger WHERE seller_id = $1), 0),
		locked_balance_cents = COALESCE((SELECT sum(locked_delta) FROM wallet_ledger WHERE seller_id = $1), 0),
		updated_at = GREATEST(updated_at, $2)
	WHERE id = $1`

// lockSeller takes the seller row lock first, so concurrent wallet events for one seller serialise.
const lockSeller = `SELECT 1 FROM sellers WHERE id = $1 FOR UPDATE`

func paymentInitiated(e event.Event) ([]Stmt, error) {
	var p struct {
		PaymentID         string `json:"payment_id"`
		SellerID          string `json:"seller_id"`
		Purpose           string `json:"purpose"`
		AmountCents       int64  `json:"amount_cents"`
		MSISDN            string `json:"msisdn"`
		CheckoutRequestID string `json:"checkout_request_id"`
		MerchantRequestID string `json:"merchant_request_id"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !validUUID(p.PaymentID) || !validUUID(p.SellerID) || e.Subject.ID != p.PaymentID || e.Subject.Type != "payment":
		return nil, fmt.Errorf("payment.initiated: subject must be the payment and seller_id a uuid")
	case p.Purpose != "topup" && p.Purpose != "activation":
		return nil, fmt.Errorf("payment.initiated: unknown purpose %q", p.Purpose)
	case p.AmountCents <= 0 || p.AmountCents%100 != 0 || p.AmountCents > MaxTopupCents:
		return nil, fmt.Errorf("payment.initiated: amount must be whole shillings up to the limit")
	case !msisdnRe.MatchString(p.MSISDN):
		return nil, fmt.Errorf("payment.initiated: msisdn must be a Kenyan mobile number in 254... form")
	case !checkoutRe.MatchString(p.CheckoutRequestID) || len(p.MerchantRequestID) > 64:
		return nil, fmt.Errorf("payment.initiated: invalid request ids")
	}
	return []Stmt{{`INSERT INTO payments (id, seller_id, purpose, amount_cents, msisdn, checkout_request_id, merchant_request_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) ON CONFLICT (id) DO NOTHING`,
		[]any{p.PaymentID, p.SellerID, p.Purpose, p.AmountCents, p.MSISDN, p.CheckoutRequestID, p.MerchantRequestID, e.Timestamp}}}, nil
}

// paymentCompleted settles a payment and, in the same transaction, does what the payment was for:
// credit the wallet (top-up) or activate the shop. Doing both in one transaction makes "paid but not
// credited" impossible. It also completes a payment already marked failed, because a late success is
// real money (for example a reconciliation gave up just before the callback arrived).
func paymentCompleted(e event.Event) ([]Stmt, error) {
	var p struct {
		PaymentID string `json:"payment_id"`
		Purpose   string `json:"purpose"`
		TransID   string `json:"trans_id"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !validUUID(p.PaymentID) || e.Subject.ID != p.PaymentID || e.Subject.Type != "payment":
		return nil, fmt.Errorf("payment.completed: subject must be the payment")
	case p.TransID != "" && !ValidReceipt(p.TransID):
		return nil, fmt.Errorf("payment.completed: invalid receipt number")
	}
	stmts := []Stmt{{`UPDATE payments SET status = 'completed', failure_reason = '', trans_id = COALESCE(NULLIF($2, ''), trans_id), updated_at = GREATEST(updated_at, $3)
			WHERE id = $1 AND status <> 'completed'`, []any{p.PaymentID, p.TransID, e.Timestamp}}}
	const owner = `(SELECT seller_id FROM payments WHERE id = $1 AND status = 'completed')`
	switch p.Purpose {
	case "topup":
		stmts = append(stmts,
			Stmt{`SELECT 1 FROM sellers WHERE id = ` + owner + ` FOR UPDATE`, []any{p.PaymentID}},
			Stmt{`INSERT INTO wallet_ledger (event_id, seller_id, reason, available_delta, locked_delta, ref, at)
				SELECT $2, p.seller_id, 'topup', p.amount_cents, 0, p.id::TEXT, $3 FROM payments p
				WHERE p.id = $1 AND p.purpose = 'topup' AND p.status = 'completed' ON CONFLICT DO NOTHING`, []any{p.PaymentID, e.ID, e.Timestamp}},
			Stmt{`UPDATE sellers SET wallet_balance_cents = COALESCE((SELECT sum(available_delta) FROM wallet_ledger WHERE seller_id = sellers.id), 0),
					locked_balance_cents = COALESCE((SELECT sum(locked_delta) FROM wallet_ledger WHERE seller_id = sellers.id), 0),
					updated_at = GREATEST(updated_at, $2)
				WHERE id = ` + owner, []any{p.PaymentID, e.Timestamp}})
	case "activation":
		stmts = append(stmts, Stmt{`UPDATE sellers SET status = 'verified', updated_at = GREATEST(updated_at, $2)
			WHERE status = 'pending' AND id = (SELECT seller_id FROM payments WHERE id = $1 AND purpose = 'activation' AND status = 'completed')`,
			[]any{p.PaymentID, e.Timestamp}})
	default:
		return nil, fmt.Errorf("payment.completed: unknown purpose %q", p.Purpose)
	}
	return stmts, nil
}

func paymentFailed(e event.Event) ([]Stmt, error) {
	var p struct {
		PaymentID string `json:"payment_id"`
		Reason    string `json:"reason"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !validUUID(p.PaymentID) || e.Subject.ID != p.PaymentID || e.Subject.Type != "payment" {
		return nil, fmt.Errorf("payment.failed: subject must be the payment")
	}
	reason := strings.TrimSpace(p.Reason)
	if len(reason) > 200 {
		reason = reason[:200]
	}
	return []Stmt{{`UPDATE payments SET status = 'failed', failure_reason = $2, updated_at = GREATEST(updated_at, $3)
		WHERE id = $1 AND status = 'pending'`, []any{p.PaymentID, reason, e.Timestamp}}}, nil
}

func paymentUnmatched(e event.Event) ([]Stmt, error) {
	var p struct {
		CheckoutRequestID string `json:"checkout_request_id"`
		Reason            string `json:"reason"`
		ResultCode        *int   `json:"result_code"`
		TransID           string `json:"trans_id"`
		AmountCents       *int64 `json:"amount_cents"`
		MSISDN            string `json:"msisdn"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !checkoutRe.MatchString(p.CheckoutRequestID) || p.Reason == "" || len(p.Reason) > 200 || len(p.TransID) > 20 || len(p.MSISDN) > 20 {
		return nil, fmt.Errorf("payment.unmatched: invalid fields")
	}
	return []Stmt{{`INSERT INTO unmatched_payments (event_id, checkout_request_id, reason, result_code, trans_id, amount_cents, msisdn, at)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, NULLIF($7, ''), $8) ON CONFLICT (event_id) DO NOTHING`,
		[]any{e.ID, p.CheckoutRequestID, p.Reason, p.ResultCode, p.TransID, p.AmountCents, p.MSISDN, e.Timestamp}}}, nil
}

// walletLock holds a lead fee: spendable -> locked. It is refused, leaving no trace but the event, if the
// seller cannot cover it or already holds a lock for the same lead (ref), so a retried or duplicated
// request never takes the fee twice and the balance can never go negative.
func walletLock(e event.Event) ([]Stmt, error) {
	var p struct {
		SellerID    string `json:"seller_id"`
		AmountCents int64  `json:"amount_cents"`
		Ref         string `json:"ref"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !validUUID(p.SellerID) || e.Subject.ID != p.SellerID || e.Subject.Type != "seller":
		return nil, fmt.Errorf("wallet.lock: subject must be the seller")
	case p.AmountCents <= 0 || p.AmountCents > MaxTopupCents:
		return nil, fmt.Errorf("wallet.lock: invalid amount")
	case len(p.Ref) > 100:
		return nil, fmt.Errorf("wallet.lock: ref too long")
	}
	return []Stmt{
		{lockSeller, []any{p.SellerID}},
		{`INSERT INTO wallet_ledger (event_id, seller_id, reason, available_delta, locked_delta, ref, at)
			SELECT $2, s.id, 'lock', $4, $3, $5, $6 FROM sellers s
			WHERE s.id = $1 AND s.wallet_balance_cents >= $3
			  AND NOT ($5 <> '' AND EXISTS (SELECT 1 FROM wallet_locks wl WHERE wl.seller_id = $1 AND wl.ref = $5))
			ON CONFLICT DO NOTHING`, []any{p.SellerID, e.ID, p.AmountCents, -p.AmountCents, p.Ref, e.Timestamp}},
		{`INSERT INTO wallet_locks (id, seller_id, amount_cents, ref, status, locked_at)
			SELECT $2, $1, $3, $4, 'held', $5 WHERE EXISTS (SELECT 1 FROM wallet_ledger WHERE event_id = $2) ON CONFLICT DO NOTHING`,
			[]any{p.SellerID, e.ID, p.AmountCents, p.Ref, e.Timestamp}},
		{recomputeBalances, []any{p.SellerID, e.Timestamp}},
	}, nil
}

// walletSettle ends a hold: capture makes the debit permanent (locked -> gone), release returns it
// (locked -> spendable). A hold settles once; the amount always comes from the lock row.
func walletSettle(e event.Event, kind string) ([]Stmt, error) {
	var p struct {
		SellerID string `json:"seller_id"`
		LockID   string `json:"lock_id"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !validUUID(p.SellerID) || !validUUID(p.LockID) || e.Subject.ID != p.SellerID || e.Subject.Type != "seller" {
		return nil, fmt.Errorf("wallet.%s: subject must be the seller and lock_id a uuid", kind)
	}
	availableDelta, status := "0", "captured"
	if kind == "release" {
		availableDelta, status = "wl.amount_cents", "released"
	}
	return []Stmt{
		{lockSeller, []any{p.SellerID}},
		{`INSERT INTO wallet_ledger (event_id, seller_id, reason, available_delta, locked_delta, ref, at)
			SELECT $2, wl.seller_id, '` + kind + `', ` + availableDelta + `, -wl.amount_cents, wl.id::TEXT, $3 FROM wallet_locks wl
			WHERE wl.id = $4 AND wl.seller_id = $1 AND wl.status = 'held' ON CONFLICT DO NOTHING`, []any{p.SellerID, e.ID, e.Timestamp, p.LockID}},
		{`UPDATE wallet_locks SET status = '` + status + `', settled_at = $2
			WHERE id = $3 AND seller_id = $1 AND status = 'held' AND EXISTS (SELECT 1 FROM wallet_ledger WHERE event_id = $4)`,
			[]any{p.SellerID, e.Timestamp, p.LockID, e.ID}},
		{recomputeBalances, []any{p.SellerID, e.Timestamp}},
	}, nil
}
