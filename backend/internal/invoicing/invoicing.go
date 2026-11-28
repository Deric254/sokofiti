// Package invoicing turns completed sales into signed eTIMS invoices. A queued invoice is sent to the
// integrator by a job that runs every minute, one shop at a time and in order, and every step is recorded
// as an event before and after the call:
//
//   - the attempt is recorded (and the trader invoice number taken) BEFORE anything is sent, so a crash
//     can never leave an invoice that was sent but not recorded;
//   - a failure that proves the integrator never saw the invoice (cannot connect) is retried with backoff,
//     three times, and gives the number back;
//   - a failure that leaves it in doubt (sent, no answer) keeps the number, is re-sent once unchanged, and a
//     "duplicate" answer then means the integrator already has it, so the receipt is fetched instead;
//   - a failure that retrying cannot fix (invalid data, rejected content, an unconfigured device) is marked
//     failed for a person, and shows in the shop's dashboard.
//
// The result: an invoice is never signed twice, and the numbers of signed invoices have no gaps.
package invoicing

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/etims"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

const (
	// MaxAttempts is how many times an unreachable integrator is tried before the invoice is marked failed.
	MaxAttempts = 3
	// StuckAfter is how long an invoice may sit in "sending" before we assume the process died mid-call.
	StuckAfter = 5 * time.Minute
	// ResendUncertainAfter is how long an invoice in doubt waits before its one automatic re-send.
	ResendUncertainAfter = 2 * time.Minute

	callTimeout = 20 * time.Second
	batch       = 200
)

var eat = time.FixedZone("EAT", 3*3600)

// DefaultBackoff is the wait before the second and third attempts.
var DefaultBackoff = []time.Duration{time.Minute, 5 * time.Minute}

// State is the part of the store the job reads, and the wait that makes an event's effect visible.
type State interface {
	DueInvoices(ctx context.Context, now time.Time, limit int) ([]store.InvoiceJob, error)
	UncertainInvoices(ctx context.Context, before time.Time, limit int) ([]store.InvoiceJob, error)
	StuckSending(ctx context.Context, before time.Time, limit int) ([]store.InvoiceJob, error)
	NextTraderSeq(ctx context.Context, sellerID string, year int) (int, error)
	WaitApplied(ctx context.Context, eventID string, timeout time.Duration) bool
}

// Signer is the integrator.
type Signer interface {
	Sign(ctx context.Context, r etims.SignRequest) (etims.Signed, error)
	Lookup(ctx context.Context, traderInvoiceNo string) (etims.Signed, error)
}

type Service struct {
	State   State
	Signer  Signer
	Emitter *emit.Emitter
	// Claim returns true if this replica may work on the key now, so replicas never send one shop's invoices at once.
	Claim func(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Log   *slog.Logger
	Now   func() time.Time
	// TaxRate is the VAT percentage on every line (the amount paid is tax-inclusive).
	TaxRate float64
	// Backoff overrides DefaultBackoff.
	Backoff []time.Duration
	// ApplyWait is how long to wait for an event to be applied before giving up on this invoice for now.
	ApplyWait time.Duration
}

// Result counts what one pass did.
type Result struct{ Signed, Deferred, Failed, Uncertain int }

func (s *Service) backoff(n int) time.Duration {
	b := s.Backoff
	if b == nil {
		b = DefaultBackoff
	}
	if n < 1 {
		n = 1
	}
	if n > len(b) {
		n = len(b)
	}
	return b[n-1]
}

func (s *Service) emit(ctx context.Context, typ, invoiceID string, payload map[string]any) (string, error) {
	payload["invoice_id"] = invoiceID
	return s.Emitter.Emit(ctx, typ, event.Actor{ID: lifecycle.SystemActorID, Role: "system"}, event.Subject{ID: invoiceID, Type: "invoice"}, payload)
}

// Flush does one pass: it gives up on invoices whose process died mid-call, sends every invoice that is
// due, and re-sends the invoices in doubt once.
func (s *Service) Flush(ctx context.Context) (Result, error) {
	var res Result
	now := s.Now()
	stuck, err := s.State.StuckSending(ctx, now.Add(-StuckAfter), batch)
	if err != nil {
		return res, err
	}
	for _, j := range stuck {
		if _, err := s.emit(ctx, "invoice.uncertain", j.ID, map[string]any{"error": "the process stopped while this invoice was being sent"}); err != nil {
			s.Log.Error("mark stuck invoice", "invoice", j.ID, "err", err)
			continue
		}
		res.Uncertain++
	}
	due, err := s.State.DueInvoices(ctx, now, batch)
	if err != nil {
		return res, err
	}
	again, err := s.State.UncertainInvoices(ctx, now.Add(-ResendUncertainAfter), batch)
	if err != nil {
		return res, err
	}
	// one shop at a time, in order: group while keeping the order the queries gave
	var order []string
	byShop := map[string][]store.InvoiceJob{}
	for _, j := range append(due, again...) {
		if _, ok := byShop[j.SellerID]; !ok {
			order = append(order, j.SellerID)
		}
		byShop[j.SellerID] = append(byShop[j.SellerID], j)
	}
	for _, shop := range order {
		if ok, err := s.Claim(ctx, "etims:"+shop, 5*time.Minute); err != nil || !ok {
			continue
		}
		for _, j := range byShop[shop] {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if err := s.attempt(ctx, j, &res); err != nil {
				s.Log.Error("invoice attempt", "invoice", j.ID, "err", err)
				break // leave the rest of this shop's queue for the next pass rather than skip ahead
			}
		}
	}
	if res != (Result{}) {
		s.Log.Info("invoices", "signed", res.Signed, "deferred", res.Deferred, "failed", res.Failed, "uncertain", res.Uncertain)
	}
	return res, nil
}

func (s *Service) request(j store.InvoiceJob, traderNo string) etims.SignRequest {
	name := strings.TrimSpace(j.ListingTitle)
	if name == "" {
		name = "Item"
	}
	code := "SOKO"
	if id := strings.ToUpper(strings.ReplaceAll(j.ListingID, "-", "")); len(id) >= 8 {
		code += id[:8]
	}
	return etims.SignRequest{
		TraderInvoiceNo: traderNo, SellerPIN: j.SellerPIN, ConfirmedAt: j.PaidAt, PaymentType: "MOBILE_MONEY",
		Lines: []etims.Line{{ItemCode: code, ItemName: name, Quantity: 1, UnitPrice: float64(j.AmountCents) / 100, TaxRate: s.TaxRate}},
	}
}

// attempt sends one invoice. A non-nil error means the invoice could not even be recorded as attempted
// (nothing was sent) and the shop's queue should wait for the next pass.
func (s *Service) attempt(ctx context.Context, j store.InvoiceJob, res *Result) error {
	if j.SellerPIN == "" {
		if _, err := s.emit(ctx, "invoice.failed", j.ID, map[string]any{"error": "add your KRA PIN to your shop details, then retry this invoice"}); err != nil {
			return err
		}
		res.Failed++
		return nil
	}
	year, seq := j.TraderYear, j.TraderSeq
	if seq == 0 {
		year = s.Now().In(eat).Year()
		var err error
		if seq, err = s.State.NextTraderSeq(ctx, j.SellerID, year); err != nil {
			return err
		}
	}
	// Recorded before anything is sent: from here on a crash leaves an invoice that is known to be in doubt.
	eid, err := s.emit(ctx, "invoice.attempted", j.ID, map[string]any{"trader_year": year, "trader_seq": seq})
	if err != nil {
		return err
	}
	wait := s.ApplyWait
	if wait == 0 {
		wait = 5 * time.Second
	}
	if !s.State.WaitApplied(ctx, eid, wait) {
		return fmt.Errorf("attempt of invoice %s was not recorded in time; nothing was sent", j.ID)
	}
	traderNo := fmt.Sprintf("INV/%d/%04d", year, seq)

	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	signed, err := s.Signer.Sign(cctx, s.request(j, traderNo))
	if etims.KindOf(err) == etims.Duplicate {
		// The integrator already holds this invoice (our earlier attempt got through): fetch its receipt.
		// If that fails too the invoice stays in doubt; it must not be re-signed or declared failed.
		if signed, err = s.Signer.Lookup(cctx, traderNo); err != nil {
			err = &etims.Error{Kind: etims.ResponseTimeout, Message: "the integrator already holds this invoice but its receipt could not be fetched: " + err.Error()}
		}
	}
	return s.record(ctx, j, signed, err, res)
}

func (s *Service) record(ctx context.Context, j store.InvoiceJob, signed etims.Signed, err error, res *Result) error {
	var typ string
	var payload map[string]any
	switch kind := etims.KindOf(err); {
	case err == nil:
		typ, payload = "invoice.signed", map[string]any{"invoice_no": signed.InvoiceNo, "receipt_signature": signed.ReceiptSignature, "qr_url": signed.QRURL, "internal_data": signed.InternalData}
		res.Signed++
	case kind == etims.ConnectionFailed && j.Attempts+1 < MaxAttempts:
		typ, payload = "invoice.deferred", map[string]any{"error": err.Error(), "next_attempt_at": s.Now().Add(s.backoff(j.Attempts + 1))}
		res.Deferred++
	case kind == etims.ConnectionFailed:
		typ, payload = "invoice.failed", map[string]any{"error": fmt.Sprintf("the integrator could not be reached after %d attempts: %v", MaxAttempts, err)}
		res.Failed++
	case kind == etims.ResponseTimeout || kind == etims.Duplicate || kind == 0:
		// Sent with no usable answer: in doubt, never retried blindly.
		typ, payload = "invoice.uncertain", map[string]any{"error": err.Error()}
		res.Uncertain++
	default: // InvalidData, Device, Request: retrying cannot help
		typ, payload = "invoice.failed", map[string]any{"error": err.Error()}
		res.Failed++
		if kind == etims.Device {
			s.Log.Error("eTIMS integrator is not set up correctly", "err", err)
		}
	}
	if _, err := s.emit(ctx, typ, j.ID, payload); err != nil {
		return fmt.Errorf("record %s for invoice %s: %w", typ, j.ID, err)
	}
	return nil
}

// Run flushes immediately and then every interval until ctx ends.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := s.Flush(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("invoice flush failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
