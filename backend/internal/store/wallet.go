package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

// Wallet is a seller's balance: Available can be spent, Locked is held for pending deals.
type Wallet struct {
	AvailableCents int64 `json:"available_cents"`
	LockedCents    int64 `json:"locked_cents"`
}

func (s *Store) SellerWallet(ctx context.Context, sellerID string) (Wallet, error) {
	var w Wallet
	err := s.DB.QueryRowContext(ctx, `SELECT wallet_balance_cents, locked_balance_cents FROM sellers WHERE id = $1`, sellerID).
		Scan(&w.AvailableCents, &w.LockedCents)
	if errors.Is(err, sql.ErrNoRows) {
		return Wallet{}, materialize.ErrNotFound
	}
	return w, err
}

// LedgerEntry is one movement. ID is the id of the event that caused it.
type LedgerEntry struct {
	ID                  string    `json:"id"`
	Reason              string    `json:"reason"`
	AvailableDeltaCents int64     `json:"available_delta_cents"`
	LockedDeltaCents    int64     `json:"locked_delta_cents"`
	Ref                 string    `json:"ref,omitempty"`
	At                  time.Time `json:"at"`
}

// LedgerPage returns up to limit entries, newest first, optionally only one reason, starting strictly
// after the (afterAt, afterID) position when afterAt is set.
func (s *Store) LedgerPage(ctx context.Context, sellerID, reason string, afterAt *time.Time, afterID string, limit int) ([]LedgerEntry, error) {
	q := `SELECT event_id, reason, available_delta, locked_delta, ref, at FROM wallet_ledger WHERE seller_id = $1`
	args := []any{sellerID}
	if reason != "" {
		args = append(args, reason)
		q += ` AND reason = $2`
	}
	if afterAt != nil {
		args = append(args, *afterAt, afterID)
		n := len(args)
		q += ` AND (at, event_id) < ($` + strconv.Itoa(n-1) + `, $` + strconv.Itoa(n) + `)`
	}
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY at DESC, event_id DESC LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LedgerEntry{}
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.ID, &e.Reason, &e.AvailableDeltaCents, &e.LockedDeltaCents, &e.Ref, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Payment is an STK Push payment the platform started.
type Payment struct {
	ID                string    `json:"id"`
	SellerID          string    `json:"-"`
	Purpose           string    `json:"purpose"`
	AmountCents       int64     `json:"amount_cents"`
	MSISDN            string    `json:"-"`
	CheckoutRequestID string    `json:"-"`
	Status            string    `json:"status"`
	FailureReason     string    `json:"failure_reason,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
}

const paymentCols = `id, seller_id, purpose, amount_cents, msisdn, checkout_request_id, status, failure_reason, created_at`

func scanPayment(row interface{ Scan(...any) error }) (Payment, error) {
	var p Payment
	err := row.Scan(&p.ID, &p.SellerID, &p.Purpose, &p.AmountCents, &p.MSISDN, &p.CheckoutRequestID, &p.Status, &p.FailureReason, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Payment{}, materialize.ErrNotFound
	}
	return p, err
}

func (s *Store) PaymentByID(ctx context.Context, id string) (Payment, error) {
	return scanPayment(s.DB.QueryRowContext(ctx, `SELECT `+paymentCols+` FROM payments WHERE id = $1`, id))
}

func (s *Store) PaymentByCheckout(ctx context.Context, checkoutRequestID string) (Payment, error) {
	return scanPayment(s.DB.QueryRowContext(ctx, `SELECT `+paymentCols+` FROM payments WHERE checkout_request_id = $1`, checkoutRequestID))
}

// HasRecentPendingPayment reports whether the seller started a payment for this purpose since the cutoff
// that has not been settled: its prompt may still be on the customer's phone.
func (s *Store) HasRecentPendingPayment(ctx context.Context, sellerID, purpose string, since time.Time) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM payments WHERE seller_id = $1 AND purpose = $2 AND status = 'pending' AND created_at > $3`,
		sellerID, purpose, since).Scan(&n)
	return n > 0, err
}

// PendingPayments returns payments still pending that were created between since and before, oldest first.
func (s *Store) PendingPayments(ctx context.Context, since, before time.Time, limit int) ([]Payment, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+paymentCols+` FROM payments WHERE status = 'pending' AND created_at > $1 AND created_at <= $2
		ORDER BY created_at LIMIT $3`, since, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// StalePendingPayments returns pending payments created on or before the cutoff, oldest first: payments
// reconciliation can no longer expect to settle.
func (s *Store) StalePendingPayments(ctx context.Context, before time.Time, limit int) ([]Payment, error) {
	return s.PendingPayments(ctx, time.Time{}, before, limit)
}

// Lock is a held lead fee.
type Lock struct {
	ID          string    `json:"lock_id"`
	SellerID    string    `json:"seller_id"`
	AmountCents int64     `json:"amount_cents"`
	Ref         string    `json:"ref,omitempty"`
	Status      string    `json:"status"`
	LockedAt    time.Time `json:"locked_at"`
}

const lockCols = `id, seller_id, amount_cents, ref, status, locked_at`

func scanLock(row interface{ Scan(...any) error }) (Lock, error) {
	var l Lock
	err := row.Scan(&l.ID, &l.SellerID, &l.AmountCents, &l.Ref, &l.Status, &l.LockedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Lock{}, materialize.ErrNotFound
	}
	return l, err
}

func (s *Store) LockByID(ctx context.Context, id string) (Lock, error) {
	return scanLock(s.DB.QueryRowContext(ctx, `SELECT `+lockCols+` FROM wallet_locks WHERE id = $1`, id))
}

func (s *Store) LockByRef(ctx context.Context, sellerID, ref string) (Lock, error) {
	return scanLock(s.DB.QueryRowContext(ctx, `SELECT `+lockCols+` FROM wallet_locks WHERE seller_id = $1 AND ref = $2`, sellerID, ref))
}

// HeldLocksBefore returns holds placed before the cutoff that were never settled, oldest first.
func (s *Store) HeldLocksBefore(ctx context.Context, before time.Time, limit int) ([]Lock, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+lockCols+` FROM wallet_locks WHERE status = 'held' AND locked_at <= $1 ORDER BY locked_at LIMIT $2`, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lock
	for rows.Next() {
		l, err := scanLock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// WalletViolation is a seller whose stored balances disagree with the ledger or with their held locks.
type WalletViolation struct {
	SellerID                   string
	Available, LedgerAvailable int64
	Locked, LedgerLocked       int64
	HeldLocks                  int64
}

// WalletViolations finds every seller whose stored balances differ from the ledger, or whose locked
// balance differs from the sum of their held locks. It returns nothing while the books balance.
func (s *Store) WalletViolations(ctx context.Context) ([]WalletViolation, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT s.id, s.wallet_balance_cents, COALESCE(l.avail, 0)::BIGINT, s.locked_balance_cents, COALESCE(l.locked, 0)::BIGINT, COALESCE(h.held, 0)::BIGINT
		FROM sellers s
		LEFT JOIN (SELECT seller_id, sum(available_delta) AS avail, sum(locked_delta) AS locked FROM wallet_ledger GROUP BY seller_id) l ON l.seller_id = s.id
		LEFT JOIN (SELECT seller_id, sum(amount_cents) AS held FROM wallet_locks WHERE status = 'held' GROUP BY seller_id) h ON h.seller_id = s.id
		WHERE s.wallet_balance_cents <> COALESCE(l.avail, 0) OR s.locked_balance_cents <> COALESCE(l.locked, 0) OR s.locked_balance_cents <> COALESCE(h.held, 0)
		ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WalletViolation
	for rows.Next() {
		var v WalletViolation
		if err := rows.Scan(&v.SellerID, &v.Available, &v.LedgerAvailable, &v.Locked, &v.LedgerLocked, &v.HeldLocks); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
