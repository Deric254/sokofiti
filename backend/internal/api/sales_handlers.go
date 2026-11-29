package api

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// PUT /v1/listings/{id}/stock {quantity?, short_code?} — how many are in stock, and the code a customer
// types as the M-Pesa account number to say which item they are paying for. An empty short_code clears it.
func (s *Server) setListingStock(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		Quantity  *int    `json:"quantity"`
		ShortCode *string `json:"short_code"`
	}
	if !decode(w, r, &in) {
		return
	}
	payload := map[string]any{}
	if in.Quantity != nil {
		if *in.Quantity < 0 || *in.Quantity > materialize.MaxStock {
			badRequest(w, "quantity must be between 0 and "+strconv.Itoa(materialize.MaxStock))
			return
		}
		payload["quantity"] = *in.Quantity
	}
	code := ""
	if in.ShortCode != nil {
		code = strings.TrimSpace(*in.ShortCode)
		if code != "" && !materialize.ValidShortCode(code) {
			badRequest(w, "short_code must be 1-12 letters, digits or hyphens")
			return
		}
		payload["short_code"] = code
	}
	if len(payload) == 0 {
		badRequest(w, "send quantity and/or short_code")
		return
	}
	sel, ok := s.loadShop(w, r, p)
	if !ok {
		return
	}
	l, ok := s.ownedListing(w, r, p)
	if !ok {
		return
	}
	if l.Status != "draft" && l.Status != "published" && l.Status != "flagged" {
		invalidState(w, "a "+l.Status+" listing's stock can no longer be changed")
		return
	}
	if code != "" {
		if other, err := s.Store.ListingByShortCode(r.Context(), sel.ID, code); err == nil && other.ID != l.ID {
			conflict(w, "you already use that short code on another listing")
			return
		}
	}
	id, err := s.Emitter.Emit(r.Context(), "listing.stock_set", s.actor(p, "seller"), event.Subject{ID: l.ID, Type: "listing"}, payload)
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	if !s.Store.Applied(r.Context(), id) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	l, err = s.Store.ListingByID(r.Context(), l.ID)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"listing": sellerView(l, nil)})
}

// pageParams reads the status filter, page size and cursor shared by the sales and invoice lists.
func pageParams(w http.ResponseWriter, r *http.Request, statuses map[string]bool) (status string, limit int, afterAt *time.Time, afterID string, ok bool) {
	q := r.URL.Query()
	status, limit = q.Get("status"), ledgerPageSize
	if status != "" && !statuses[status] {
		badRequest(w, "unknown status")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > ledgerPageMax {
			badRequest(w, "limit must be 1-"+strconv.Itoa(ledgerPageMax))
			return
		}
		limit = n
	}
	if c := q.Get("cursor"); c != "" {
		at, id, valid := decodeLedgerCursor(c)
		if !valid {
			badRequest(w, "invalid cursor")
			return
		}
		afterAt, afterID = &at, id
	}
	return status, limit, afterAt, afterID, true
}

// GET /v1/sales?status=completed|unmatched — the shop's till payments, each with its invoice status.
func (s *Server) listSales(w http.ResponseWriter, r *http.Request, p principal) {
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	status, limit, afterAt, afterID, ok := pageParams(w, r, map[string]bool{"completed": true, "unmatched": true})
	if !ok {
		return
	}
	rows, err := s.Store.SalesPage(r.Context(), sel.ID, status, afterAt, afterID, limit+1)
	if err != nil {
		s.Log.Error("sales", "err", err)
		internalErr(w)
		return
	}
	resp := map[string]any{}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		resp["next_cursor"] = encodeLedgerCursor(last.CreatedAt, last.ID)
	}
	resp["sales"] = rows
	writeJSON(w, http.StatusOK, resp)
}

// POST /v1/sales/{id}/assign {listing_id} — match an unmatched payment to one of the shop's listings by hand.
// It then does what a matched payment does: takes one from stock and queues the invoice.
func (s *Server) assignSale(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		ListingID string `json:"listing_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) || !uuidRe.MatchString(in.ListingID) {
		badRequest(w, "a valid sale id and listing_id are required")
		return
	}
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	sale, err := s.Store.SaleForShop(r.Context(), sel.ID, id)
	if errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "payment not found")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	if sale.Status != "unmatched" {
		invalidState(w, "this payment is already matched to a listing")
		return
	}
	l, err := s.Store.ListingByID(r.Context(), in.ListingID)
	if errors.Is(err, materialize.ErrNotFound) || (err == nil && (l.SellerID != sel.ID || l.Status == "deleted")) {
		notFound(w, "listing not found")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	eid, err := s.Emitter.Emit(r.Context(), "sale.assigned", s.actor(p, "seller"), event.Subject{ID: sale.ID, Type: "sale"},
		map[string]any{"listing_id": l.ID, "invoice_id": event.NewUUID()})
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	if !s.Store.Applied(r.Context(), eid) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	sale, err = s.Store.SaleForShop(r.Context(), sel.ID, id)
	if err != nil {
		internalErr(w)
		return
	}
	if sale.Status != "completed" {
		conflict(w, "could not match this payment; try again")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sale": sale})
}

// GET /v1/invoices?status=pending|sending|generated|failed|uncertain
func (s *Server) listInvoices(w http.ResponseWriter, r *http.Request, p principal) {
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return
	}
	status, limit, afterAt, afterID, ok := pageParams(w, r, map[string]bool{"pending": true, "sending": true, "generated": true, "failed": true, "uncertain": true})
	if !ok {
		return
	}
	rows, err := s.Store.InvoicesPage(r.Context(), sel.ID, status, afterAt, afterID, limit+1)
	if err != nil {
		s.Log.Error("invoices", "err", err)
		internalErr(w)
		return
	}
	resp := map[string]any{}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		resp["next_cursor"] = encodeLedgerCursor(last.CreatedAt, last.ID)
	}
	resp["invoices"] = rows
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) shopInvoice(w http.ResponseWriter, r *http.Request, p principal) (store.Seller, store.InvoiceSummary, bool) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		badRequest(w, "invalid invoice id")
		return store.Seller{}, store.InvoiceSummary{}, false
	}
	sel, ok := s.sellerOf(w, r, p)
	if !ok {
		return sel, store.InvoiceSummary{}, false
	}
	inv, err := s.Store.InvoiceForShop(r.Context(), sel.ID, id)
	if errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "invoice not found")
		return sel, inv, false
	}
	if err != nil {
		internalErr(w)
		return sel, inv, false
	}
	return sel, inv, true
}

// GET /v1/invoices/{id}
func (s *Server) getInvoice(w http.ResponseWriter, r *http.Request, p principal) {
	if _, inv, ok := s.shopInvoice(w, r, p); ok {
		writeJSON(w, http.StatusOK, map[string]any{"invoice": inv})
	}
}

// POST /v1/invoices/{id}/retry — send a failed invoice again once what was wrong (usually the KRA PIN) is fixed.
func (s *Server) retryInvoice(w http.ResponseWriter, r *http.Request, p principal) {
	sel, inv, ok := s.shopInvoice(w, r, p)
	if !ok {
		return
	}
	switch inv.Status {
	case "failed":
	case "uncertain":
		invalidState(w, "this invoice is being checked with the integrator and cannot be re-sent by hand")
		return
	default:
		invalidState(w, "only a failed invoice can be retried")
		return
	}
	eid, err := s.Emitter.Emit(r.Context(), "invoice.requeued", s.actor(p, "seller"), event.Subject{ID: inv.ID, Type: "invoice"}, map[string]any{"invoice_id": inv.ID})
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	if !s.Store.Applied(r.Context(), eid) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	inv, err = s.Store.InvoiceForShop(r.Context(), sel.ID, inv.ID)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invoice": inv})
}

// ---- Lipa na M-Pesa (C2B): customers paying a shop's till ----

// looseString reads a JSON string or number as text; Daraja sends the same field either way.
func looseString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// amountCents reads "34500.00" or 34500 as cents, refusing anything that is not a sane positive amount.
func amountCents(raw json.RawMessage) (int64, bool) {
	f, err := strconv.ParseFloat(looseString(raw), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, false
	}
	c := int64(math.Round(f * 100))
	return c, c > 0 && c <= materialize.MaxSaleCents
}

type c2bPayload struct {
	TransID           string          `json:"TransID"`
	TransTime         string          `json:"TransTime"`
	TransAmount       json.RawMessage `json:"TransAmount"`
	BusinessShortCode json.RawMessage `json:"BusinessShortCode"`
	BillRefNumber     json.RawMessage `json:"BillRefNumber"`
	MSISDN            json.RawMessage `json:"MSISDN"`
	FirstName         string          `json:"FirstName"`
	MiddleName        string          `json:"MiddleName"`
	LastName          string          `json:"LastName"`
}

func c2bAck(w http.ResponseWriter) {
	// Daraja's C2B answers carry ResultCode as a string.
	writeJSON(w, http.StatusOK, map[string]any{"ResultCode": "0", "ResultDesc": "Accepted"})
}

func (s *Server) c2bAuthorised(w http.ResponseWriter, r *http.Request) bool {
	if s.CallbackSecret == "" || !secretEqual(r.PathValue("token"), s.CallbackSecret) {
		notFound(w, "not found")
		return false
	}
	return true
}

// POST /v1/payments/mpesa/c2b/{secret}/validation — Safaricom asks whether to accept a payment before it
// completes. Every payment is accepted: money must never be refused for a bookkeeping reason; one that
// cannot be matched is kept as unmatched instead.
func (s *Server) c2bValidation(w http.ResponseWriter, r *http.Request) {
	if s.c2bAuthorised(w, r) {
		c2bAck(w)
	}
}

// POST /v1/payments/mpesa/c2b/{secret}/confirmation — a customer paid a till. The payment is matched to the
// shop by the till it was paid to and to the listing by the account number (the listing's short code), then
// recorded as a sale; the sale takes one from stock and queues its invoice in the same transaction.
// Redelivery is harmless: the receipt number is unique, and stock moves once per sale.
func (s *Server) c2bConfirmation(w http.ResponseWriter, r *http.Request) {
	if !s.c2bAuthorised(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var in c2bPayload
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || !materialize.ValidReceipt(in.TransID) {
		badRequest(w, "invalid payment notification")
		return
	}
	cents, ok := amountCents(in.TransAmount)
	if !ok {
		badRequest(w, "invalid amount")
		return
	}
	ctx := r.Context()
	dupKey := "c2b:" + in.TransID
	if n, err := s.Redis.Exists(ctx, dupKey).Result(); err == nil && n > 0 {
		c2bAck(w) // a redelivery we already handled
		return
	}
	till, bill := looseString(in.BusinessShortCode), looseString(in.BillRefNumber)
	if len(bill) > 40 {
		bill = bill[:40]
	}
	sellerID, listingID := "", ""
	switch {
	case till != "":
		if sel, err := s.Store.SellerByTill(ctx, till); err == nil {
			sellerID = sel.ID
			if ref, err := s.Store.ListingByShortCode(ctx, sel.ID, bill); bill != "" && err == nil {
				listingID = ref.ID
			}
		}
	case bill != "": // no till in the notification: usable only if the code names exactly one listing
		if refs, err := s.Store.ListingsByShortCode(ctx, bill, 2); err == nil && len(refs) == 1 {
			sellerID, listingID = refs[0].SellerID, refs[0].ID
		}
	}
	paidAt, err := time.ParseInLocation("20060102150405", in.TransTime, time.FixedZone("EAT", 3*3600))
	if err != nil {
		paidAt = s.Now()
	}
	saleID := event.DeterministicID("sale", in.TransID) // the receipt is the identity: a redelivery is the same sale
	payload := map[string]any{"sale_id": saleID, "trans_id": in.TransID, "amount_cents": cents, "bill_ref": bill, "business_shortcode": till,
		"msisdn": looseString(in.MSISDN), "payer_name": strings.TrimSpace(strings.Join(strings.Fields(in.FirstName+" "+in.MiddleName+" "+in.LastName), " ")), "paid_at": paidAt}
	if sellerID != "" {
		payload["seller_id"] = sellerID
	}
	if listingID != "" {
		payload["listing_id"], payload["invoice_id"] = listingID, event.DeterministicID("invoice", in.TransID)
	}
	if _, err := s.Emitter.Emit(ctx, "sale.recorded", s.systemActor(), event.Subject{ID: saleID, Type: "sale"}, payload,
		event.WithID(event.DeterministicID("sale.recorded", in.TransID))); err != nil {
		s.Log.Error("emit sale.recorded", "trans", in.TransID, "err", err)
		unavailable(w, "try again") // not acknowledged: Safaricom may deliver it again
		return
	}
	s.Redis.Set(ctx, dupKey, 1, 24*time.Hour)
	c2bAck(w)
}
