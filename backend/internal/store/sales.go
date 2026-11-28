package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

// ListingRef is a listing found by its short code.
type ListingRef struct{ ID, SellerID string }

// ListingByShortCode finds one shop's listing by the code a customer typed (case-insensitive).
func (s *Store) ListingByShortCode(ctx context.Context, sellerID, code string) (ListingRef, error) {
	var r ListingRef
	err := s.DB.QueryRowContext(ctx, `SELECT id, seller_id FROM listings WHERE seller_id = $1 AND lower(short_code) = lower($2)`, sellerID, code).Scan(&r.ID, &r.SellerID)
	if errors.Is(err, sql.ErrNoRows) {
		return ListingRef{}, materialize.ErrNotFound
	}
	return r, err
}

// ListingsByShortCode finds listings with this short code in any shop, at most limit of them. It is only
// used when a payment does not say which till it was made to.
func (s *Store) ListingsByShortCode(ctx context.Context, code string, limit int) ([]ListingRef, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, seller_id FROM listings WHERE lower(short_code) = lower($1) LIMIT $2`, code, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ListingRef
	for rows.Next() {
		var r ListingRef
		if err := rows.Scan(&r.ID, &r.SellerID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// InvoiceSummary is the invoice as the shop sees it.
type InvoiceSummary struct {
	ID               string     `json:"id"`
	SaleID           string     `json:"sale_id,omitempty"`
	Status           string     `json:"status"`
	TraderInvoiceNo  string     `json:"trader_invoice_no,omitempty"`
	InvoiceNo        string     `json:"invoice_no,omitempty"`
	ReceiptSignature string     `json:"receipt_signature,omitempty"`
	QRURL            string     `json:"qr_url,omitempty"`
	Attempts         int        `json:"attempts"`
	LastError        string     `json:"last_error,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	SignedAt         *time.Time `json:"signed_at,omitempty"`
}

const invoiceCols = `i.id, i.sale_id, i.status, COALESCE(i.trader_invoice_no, ''), COALESCE(i.invoice_no, ''), COALESCE(i.receipt_signature, ''),
	COALESCE(i.qr_url, ''), i.attempts, i.last_error, i.created_at, i.signed_at`

func scanInvoice(row interface{ Scan(...any) error }) (InvoiceSummary, error) {
	var v InvoiceSummary
	err := row.Scan(&v.ID, &v.SaleID, &v.Status, &v.TraderInvoiceNo, &v.InvoiceNo, &v.ReceiptSignature, &v.QRURL, &v.Attempts, &v.LastError, &v.CreatedAt, &v.SignedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return InvoiceSummary{}, materialize.ErrNotFound
	}
	return v, err
}

// InvoiceForShop returns an invoice only if it belongs to the shop.
func (s *Store) InvoiceForShop(ctx context.Context, sellerID, id string) (InvoiceSummary, error) {
	return scanInvoice(s.DB.QueryRowContext(ctx, `SELECT `+invoiceCols+` FROM invoices i WHERE i.id = $1 AND i.seller_id = $2`, id, sellerID))
}

// InvoicesPage lists a shop's invoices, newest first, optionally one status, after the (afterAt, afterID) cursor.
func (s *Store) InvoicesPage(ctx context.Context, sellerID, status string, afterAt *time.Time, afterID string, limit int) ([]InvoiceSummary, error) {
	q, args := `SELECT `+invoiceCols+` FROM invoices i WHERE i.seller_id = $1`, []any{sellerID}
	if status != "" {
		args = append(args, status)
		q += ` AND i.status = $` + strconv.Itoa(len(args))
	}
	if afterAt != nil {
		args = append(args, *afterAt, afterID)
		q += ` AND (i.created_at, i.id) < ($` + strconv.Itoa(len(args)-1) + `, $` + strconv.Itoa(len(args)) + `)`
	}
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY i.created_at DESC, i.id DESC LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InvoiceSummary{}
	for rows.Next() {
		v, err := scanInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Sale is a customer's payment to a shop's till.
type Sale struct {
	ID          string          `json:"id"`
	SellerID    string          `json:"-"`
	ListingID   string          `json:"listing_id,omitempty"`
	TransID     string          `json:"trans_id"`
	AmountCents int64           `json:"amount_cents"`
	BillRef     string          `json:"bill_ref,omitempty"`
	PayerName   string          `json:"payer_name,omitempty"`
	MSISDN      string          `json:"msisdn,omitempty"`
	Status      string          `json:"status"`
	Oversold    bool            `json:"oversold,omitempty"`
	PaidAt      time.Time       `json:"paid_at"`
	CreatedAt   time.Time       `json:"-"`
	Invoice     *InvoiceSummary `json:"invoice,omitempty"`
}

const saleCols = `s.id, COALESCE(s.seller_id::TEXT, ''), COALESCE(s.listing_id::TEXT, ''), s.trans_id, s.amount_cents, s.bill_ref, s.payer_name, s.msisdn,
	s.status, s.oversold, s.paid_at, s.created_at, i.id::TEXT, i.status, COALESCE(i.trader_invoice_no, ''), COALESCE(i.invoice_no, ''),
	COALESCE(i.receipt_signature, ''), COALESCE(i.qr_url, ''), COALESCE(i.attempts, 0), COALESCE(i.last_error, ''), i.created_at, i.signed_at`

func scanSale(row interface{ Scan(...any) error }) (Sale, error) {
	var v Sale
	var inv InvoiceSummary
	var invID, invStatus sql.NullString
	var invCreated sql.NullTime
	err := row.Scan(&v.ID, &v.SellerID, &v.ListingID, &v.TransID, &v.AmountCents, &v.BillRef, &v.PayerName, &v.MSISDN, &v.Status, &v.Oversold, &v.PaidAt, &v.CreatedAt,
		&invID, &invStatus, &inv.TraderInvoiceNo, &inv.InvoiceNo, &inv.ReceiptSignature, &inv.QRURL, &inv.Attempts, &inv.LastError, &invCreated, &inv.SignedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Sale{}, materialize.ErrNotFound
	}
	if err != nil {
		return Sale{}, err
	}
	if invID.Valid {
		inv.ID, inv.SaleID, inv.Status, inv.CreatedAt = invID.String, v.ID, invStatus.String, invCreated.Time
		v.Invoice = &inv
	}
	return v, nil
}

// SaleForShop returns a sale only if it belongs to the shop.
func (s *Store) SaleForShop(ctx context.Context, sellerID, id string) (Sale, error) {
	return scanSale(s.DB.QueryRowContext(ctx, `SELECT `+saleCols+` FROM sales s LEFT JOIN invoices i ON i.sale_id = s.id WHERE s.id = $1 AND s.seller_id = $2`, id, sellerID))
}

// SalesPage lists a shop's sales (with their invoice status), newest first, optionally one status.
func (s *Store) SalesPage(ctx context.Context, sellerID, status string, afterAt *time.Time, afterID string, limit int) ([]Sale, error) {
	q, args := `SELECT `+saleCols+` FROM sales s LEFT JOIN invoices i ON i.sale_id = s.id WHERE s.seller_id = $1`, []any{sellerID}
	if status != "" {
		args = append(args, status)
		q += ` AND s.status = $` + strconv.Itoa(len(args))
	}
	if afterAt != nil {
		args = append(args, *afterAt, afterID)
		q += ` AND (s.created_at, s.id) < ($` + strconv.Itoa(len(args)-1) + `, $` + strconv.Itoa(len(args)) + `)`
	}
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY s.created_at DESC, s.id DESC LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Sale{}
	for rows.Next() {
		v, err := scanSale(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// InvoiceJob is everything the invoicing job needs to send one invoice to the integrator.
type InvoiceJob struct {
	ID, SaleID, SellerID, Status string
	Attempts                     int
	Resent                       bool
	TraderYear, TraderSeq        int // zero until the first attempt
	AmountCents                  int64
	PaidAt                       time.Time
	ListingID, ListingTitle      string
	ListingShortCode             string
	SellerPIN, ShopName          string
	UpdatedAt                    time.Time
}

const jobCols = `i.id, i.sale_id, i.seller_id, i.status, i.attempts, i.resent, COALESCE(i.trader_year, 0), COALESCE(i.trader_seq, 0),
	s.amount_cents, s.paid_at, COALESCE(s.listing_id::TEXT, ''), COALESCE(l.title, ''), COALESCE(l.short_code, ''),
	COALESCE(sl.kra_pin, ''), sl.shop_name, i.updated_at`

func (s *Store) jobs(ctx context.Context, where string, args ...any) ([]InvoiceJob, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+jobCols+` FROM invoices i JOIN sales s ON s.id = i.sale_id JOIN sellers sl ON sl.id = i.seller_id
		LEFT JOIN listings l ON l.id = s.listing_id WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InvoiceJob
	for rows.Next() {
		var j InvoiceJob
		if err := rows.Scan(&j.ID, &j.SaleID, &j.SellerID, &j.Status, &j.Attempts, &j.Resent, &j.TraderYear, &j.TraderSeq, &j.AmountCents, &j.PaidAt,
			&j.ListingID, &j.ListingTitle, &j.ListingShortCode, &j.SellerPIN, &j.ShopName, &j.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// DueInvoices returns pending invoices whose time has come, oldest first (so a shop's invoices go out in order).
func (s *Store) DueInvoices(ctx context.Context, now time.Time, limit int) ([]InvoiceJob, error) {
	return s.jobs(ctx, `i.status = 'pending' AND i.next_attempt_at <= $1 ORDER BY i.seller_id, i.created_at, i.id LIMIT $2`, now, limit)
}

// UncertainInvoices returns invoices that were sent without an answer, have not yet been re-sent, and
// have waited since before the cutoff.
func (s *Store) UncertainInvoices(ctx context.Context, before time.Time, limit int) ([]InvoiceJob, error) {
	return s.jobs(ctx, `i.status = 'uncertain' AND NOT i.resent AND i.updated_at <= $1 ORDER BY i.updated_at, i.id LIMIT $2`, before, limit)
}

// StuckSending returns invoices marked as being sent whose process stopped before recording the outcome.
func (s *Store) StuckSending(ctx context.Context, before time.Time, limit int) ([]InvoiceJob, error) {
	return s.jobs(ctx, `i.status = 'sending' AND i.updated_at <= $1 ORDER BY i.updated_at, i.id LIMIT $2`, before, limit)
}

// NextTraderSeq is the next trader invoice number for the shop in the year: one more than the highest in use.
func (s *Store) NextTraderSeq(ctx context.Context, sellerID string, year int) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(max(trader_seq), 0) + 1 FROM invoices WHERE seller_id = $1 AND trader_year = $2`, sellerID, year).Scan(&n)
	return n, err
}
