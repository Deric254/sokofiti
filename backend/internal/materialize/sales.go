package materialize

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

const (
	MaxStock = 100_000
	// MaxSaleCents bounds a single till payment (M-Pesa itself caps a transaction at KES 250,000).
	MaxSaleCents = 250_000 * 100
)

var shortCodeRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9\-]{0,11}$`)

// ValidShortCode reports whether s can be a listing's short code: 1-12 letters, digits or hyphens.
func ValidShortCode(s string) bool { return shortCodeRe.MatchString(s) }

// listingStockSet changes how many of a listing are in stock and/or its short code. An empty short code
// clears it. A sold or expired listing keeps its stock: it is a record, not stock.
func listingStockSet(e event.Event) ([]Stmt, error) {
	var p struct {
		Quantity  *int    `json:"quantity"`
		ShortCode *string `json:"short_code"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !validUUID(e.Subject.ID) || e.Subject.Type != "listing":
		return nil, fmt.Errorf("listing.stock_set: subject must be the listing")
	case p.Quantity == nil && p.ShortCode == nil:
		return nil, fmt.Errorf("listing.stock_set: nothing to set")
	case p.Quantity != nil && (*p.Quantity < 0 || *p.Quantity > MaxStock):
		return nil, fmt.Errorf("listing.stock_set: quantity must be 0..%d", MaxStock)
	case p.ShortCode != nil && *p.ShortCode != "" && !ValidShortCode(*p.ShortCode):
		return nil, fmt.Errorf("listing.stock_set: short_code must be 1-12 letters, digits or hyphens")
	}
	return []Stmt{{`UPDATE listings SET quantity = COALESCE($2::INT, quantity),
			short_code = CASE WHEN $3::TEXT IS NULL THEN short_code ELSE NULLIF($3::TEXT, '') END, updated_at = $4
		WHERE id = $1 AND status IN ('draft', 'published', 'flagged')`, []any{e.Subject.ID, p.Quantity, p.ShortCode, e.Timestamp}}}, nil
}

// saleApplied is what a matched sale does to the world, in order: flag it oversold if there was nothing to
// sell, take one from stock (and mark the listing sold when that was the last), mark the stock as applied,
// and queue the invoice. Every statement is guarded by the sale's stock_applied flag, so applying the same
// sale twice, from a replayed event or from a manual assignment racing a delivery, changes nothing.
func saleApplied(saleID, invoiceID string, ts time.Time) []Stmt {
	const pending = `EXISTS (SELECT 1 FROM sales s WHERE s.id = $1 AND s.status = 'completed' AND NOT s.stock_applied)`
	return []Stmt{
		{`UPDATE sales SET oversold = true WHERE id = $1 AND status = 'completed' AND NOT stock_applied
			AND NOT EXISTS (SELECT 1 FROM listings l WHERE l.id = sales.listing_id AND l.quantity > 0 AND l.status = 'published')`, []any{saleID}},
		{`UPDATE listings SET quantity = quantity - 1,
				status = CASE WHEN quantity - 1 = 0 THEN 'sold' ELSE status END,
				sold_at = CASE WHEN quantity - 1 = 0 THEN $2 ELSE sold_at END, updated_at = $2
			WHERE quantity > 0 AND status = 'published' AND ` + `id = (SELECT listing_id FROM sales WHERE id = $1) AND ` + pending, []any{saleID, ts}},
		{`INSERT INTO invoices (id, sale_id, seller_id, status, next_attempt_at, created_at, updated_at)
			SELECT $2, s.id, s.seller_id, 'pending', $3, $3, $3 FROM sales s
			WHERE s.id = $1 AND s.status = 'completed' AND s.seller_id IS NOT NULL AND NOT s.stock_applied ON CONFLICT DO NOTHING`, []any{saleID, invoiceID, ts}},
		{`UPDATE sales SET stock_applied = true WHERE id = $1 AND status = 'completed' AND NOT stock_applied`, []any{saleID}},
	}
}

// saleRecorded stores a customer's payment to a shop's till. The payment is always kept (money was
// received); whether it also moves stock and queues an invoice depends on whether it was matched to a listing.
func saleRecorded(e event.Event) ([]Stmt, error) {
	var p struct {
		SaleID            string    `json:"sale_id"`
		InvoiceID         string    `json:"invoice_id"`
		SellerID          string    `json:"seller_id"`
		ListingID         string    `json:"listing_id"`
		TransID           string    `json:"trans_id"`
		AmountCents       int64     `json:"amount_cents"`
		BillRef           string    `json:"bill_ref"`
		BusinessShortcode string    `json:"business_shortcode"`
		MSISDN            string    `json:"msisdn"`
		PayerName         string    `json:"payer_name"`
		PaidAt            time.Time `json:"paid_at"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	matched := p.ListingID != ""
	switch {
	case !validUUID(p.SaleID) || e.Subject.ID != p.SaleID || e.Subject.Type != "sale":
		return nil, fmt.Errorf("sale.recorded: subject must be the sale")
	case !ValidReceipt(p.TransID):
		return nil, fmt.Errorf("sale.recorded: invalid receipt number")
	case p.AmountCents <= 0 || p.AmountCents > MaxSaleCents:
		return nil, fmt.Errorf("sale.recorded: amount out of range")
	case p.SellerID != "" && !validUUID(p.SellerID):
		return nil, fmt.Errorf("sale.recorded: seller_id must be a uuid")
	case matched && (!validUUID(p.ListingID) || p.SellerID == "" || !validUUID(p.InvoiceID)):
		return nil, fmt.Errorf("sale.recorded: a matched sale needs seller_id, listing_id and invoice_id")
	case p.PaidAt.IsZero() || len(p.BillRef) > 40 || len(p.BusinessShortcode) > 12 || len(p.MSISDN) > 80 || len(p.PayerName) > 120:
		return nil, fmt.Errorf("sale.recorded: invalid fields")
	}
	status, listing, seller := "unmatched", any(nil), any(nil)
	if matched {
		status, listing = "completed", p.ListingID
	}
	if p.SellerID != "" {
		seller = p.SellerID
	}
	stmts := []Stmt{{`INSERT INTO sales (id, event_id, seller_id, listing_id, trans_id, amount_cents, bill_ref, business_shortcode, msisdn, payer_name, status, paid_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) ON CONFLICT DO NOTHING`,
		[]any{p.SaleID, e.ID, seller, listing, p.TransID, p.AmountCents, strings.TrimSpace(p.BillRef), p.BusinessShortcode, p.MSISDN,
			strings.TrimSpace(p.PayerName), status, p.PaidAt, e.Timestamp}}}
	if matched {
		stmts = append(stmts, saleApplied(p.SaleID, p.InvoiceID, e.Timestamp)...)
	}
	return stmts, nil
}

// saleAssigned is a shop matching an unmatched payment to one of its own listings by hand.
func saleAssigned(e event.Event) ([]Stmt, error) {
	var p struct {
		ListingID string `json:"listing_id"`
		InvoiceID string `json:"invoice_id"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !validUUID(e.Subject.ID) || e.Subject.Type != "sale" || !validUUID(p.ListingID) || !validUUID(p.InvoiceID) {
		return nil, fmt.Errorf("sale.assigned: subject must be the sale; listing_id and invoice_id must be uuids")
	}
	stmts := []Stmt{{`UPDATE sales SET listing_id = $2, status = 'completed'
		WHERE id = $1 AND status = 'unmatched' AND seller_id IS NOT NULL
		  AND EXISTS (SELECT 1 FROM listings l WHERE l.id = $2 AND l.seller_id = sales.seller_id)`, []any{e.Subject.ID, p.ListingID}}}
	return append(stmts, saleApplied(e.Subject.ID, p.InvoiceID, e.Timestamp)...), nil
}

// invoiceEvent applies one step of an invoice's life. Each step is allowed only from the states it can
// follow, so a duplicated or reordered event cannot move an invoice backwards.
func invoiceEvent(e event.Event) ([]Stmt, error) {
	var p struct {
		InvoiceID        string    `json:"invoice_id"`
		TraderYear       int       `json:"trader_year"`
		TraderSeq        int       `json:"trader_seq"`
		InvoiceNo        string    `json:"invoice_no"`
		ReceiptSignature string    `json:"receipt_signature"`
		QRURL            string    `json:"qr_url"`
		InternalData     string    `json:"internal_data"`
		Error            string    `json:"error"`
		NextAttemptAt    time.Time `json:"next_attempt_at"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !validUUID(p.InvoiceID) || e.Subject.ID != p.InvoiceID || e.Subject.Type != "invoice" {
		return nil, fmt.Errorf("%s: subject must be the invoice", e.Type)
	}
	msg := strings.TrimSpace(p.Error)
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300])
	}
	id, ts := p.InvoiceID, e.Timestamp
	switch e.Type {
	case "invoice.attempted":
		if p.TraderYear < 2000 || p.TraderYear > 2200 || p.TraderSeq < 1 {
			return nil, fmt.Errorf("invoice.attempted: invalid trader invoice number")
		}
		no := fmt.Sprintf("INV/%d/%04d", p.TraderYear, p.TraderSeq)
		return []Stmt{{`UPDATE invoices SET status = 'sending', attempts = attempts + 1, resent = resent OR status = 'uncertain',
				trader_year = COALESCE(trader_year, $2), trader_seq = COALESCE(trader_seq, $3), trader_invoice_no = COALESCE(trader_invoice_no, $4), updated_at = $5
			WHERE id = $1 AND status IN ('pending', 'uncertain')`, []any{id, p.TraderYear, p.TraderSeq, no, ts}}}, nil
	case "invoice.signed":
		if p.InvoiceNo == "" || len(p.InvoiceNo) > 60 || len(p.ReceiptSignature) > 200 || len(p.QRURL) > 500 || len(p.InternalData) > 500 {
			return nil, fmt.Errorf("invoice.signed: invalid receipt fields")
		}
		return []Stmt{{`UPDATE invoices SET status = 'generated', invoice_no = $2, receipt_signature = NULLIF($3, ''), qr_url = NULLIF($4, ''),
				internal_data = NULLIF($5, ''), last_error = '', signed_at = $6, updated_at = $6
			WHERE id = $1 AND status IN ('sending', 'uncertain')`, []any{id, p.InvoiceNo, p.ReceiptSignature, p.QRURL, p.InternalData, ts}}}, nil
	case "invoice.deferred":
		if p.NextAttemptAt.IsZero() {
			return nil, fmt.Errorf("invoice.deferred: next_attempt_at is required")
		}
		return []Stmt{
			// The integrator never accepted it, so the number it was given goes back for the next invoice...
			{`UPDATE invoices SET status = 'pending', trader_year = NULL, trader_seq = NULL, trader_invoice_no = NULL,
				last_error = $2, next_attempt_at = $3, updated_at = $4 WHERE id = $1 AND status = 'sending' AND NOT resent`, []any{id, msg, p.NextAttemptAt, ts}},
			// ...unless it was in doubt before (the integrator may hold it): then the number stays with it.
			{`UPDATE invoices SET status = 'pending', last_error = $2, next_attempt_at = $3, updated_at = $4
				WHERE id = $1 AND status = 'sending' AND resent`, []any{id, msg, p.NextAttemptAt, ts}},
		}, nil
	case "invoice.failed":
		return []Stmt{
			// never accepted by the integrator: release the number
			{`UPDATE invoices SET status = 'failed', trader_year = NULL, trader_seq = NULL, trader_invoice_no = NULL, last_error = $2, updated_at = $3
				WHERE id = $1 AND status IN ('pending', 'sending') AND NOT resent`, []any{id, msg, ts}},
			// it was in doubt before (the integrator may hold it): the number stays with it
			{`UPDATE invoices SET status = 'failed', last_error = $2, updated_at = $3
				WHERE id = $1 AND status IN ('pending', 'sending', 'uncertain') AND resent`, []any{id, msg, ts}},
			{`UPDATE invoices SET status = 'failed', last_error = $2, updated_at = $3 WHERE id = $1 AND status = 'uncertain'`, []any{id, msg, ts}},
		}, nil
	case "invoice.uncertain":
		return []Stmt{{`UPDATE invoices SET status = 'uncertain', last_error = $2, updated_at = $3 WHERE id = $1 AND status = 'sending'`, []any{id, msg, ts}}}, nil
	default: // invoice.requeued: a person fixed what was wrong and asked again
		return []Stmt{{`UPDATE invoices SET status = 'pending', attempts = 0, last_error = '', next_attempt_at = $2, updated_at = $2
			WHERE id = $1 AND status = 'failed'`, []any{id, ts}}}, nil
	}
}
