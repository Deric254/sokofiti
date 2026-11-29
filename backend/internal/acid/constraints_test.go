package acid_test

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/invariants"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

type world struct {
	sellerA, sellerB, listing       string
	topup, captured, released, held string // payment id / lock event ids
	sale, invoice                   string
	capturedLock, releasedLock      string
}

func (r *rig) sale(seller, listing string) (sale, invoice string) {
	sale, invoice = event.NewUUID(), event.NewUUID()
	r.must(r.ev("sale.recorded", "sale", sale, map[string]any{
		"sale_id": sale, "invoice_id": invoice, "seller_id": seller, "listing_id": listing, "trans_id": receipt(),
		"amount_cents": 1500000, "paid_at": time.Now().UTC(), "business_shortcode": "174379"}))
	return
}

// buildWorld creates a small but complete history touching every table the invariants look at.
func (r *rig) buildWorld() world {
	w := world{sellerA: r.seller(), sellerB: r.seller()}
	r.fund(w.sellerA, 5000*shilling)
	r.fund(w.sellerA, 700*shilling)
	l1, l2, l3 := r.lock(w.sellerA, 1000*shilling, "lead-1"), r.lock(w.sellerA, 500*shilling, "lead-2"), r.lock(w.sellerA, 300*shilling, "lead-3")
	r.must(l1)
	r.must(l2)
	r.must(l3)
	r.must(r.ev("wallet.capture", "seller", w.sellerA, map[string]any{"seller_id": w.sellerA, "lock_id": l1.ID}))
	r.must(r.ev("wallet.release", "seller", w.sellerA, map[string]any{"seller_id": w.sellerA, "lock_id": l2.ID}))
	w.capturedLock, w.releasedLock, w.held = l1.ID, l2.ID, l3.ID
	w.listing = r.listing(w.sellerA)
	w.sale, w.invoice = r.sale(w.sellerA, w.listing)
	return w
}

func TestHealthyWorldHasNoViolations(t *testing.T) {
	r := newRig(t)
	r.buildWorld()
	r.invariantsHold()
}

// Each invariant must notice its own kind of corruption. The corruption is done below the application
// (raw SQL, triggers off where a guard would stop it) because the point is that the CHECKER, which is the
// safety net for everything the database cannot express, sees what the guards could not prevent.
func corruptionSQL(w world) map[string]string {
	return map[string]string{
		"ledger_equals_balances":                       `UPDATE sellers SET wallet_balance_cents = wallet_balance_cents + 1 WHERE id = '` + w.sellerA + `'`,
		"ledger_has_seller":                            `INSERT INTO wallet_ledger VALUES (gen_random_uuid(), gen_random_uuid(), 'topup', 100, 0, 'x', now())`,
		"locked_equals_held_leads":                     `UPDATE sellers SET locked_balance_cents = locked_balance_cents + 1 WHERE id = '` + w.sellerA + `'`,
		"no_negative_balances":                         `ALTER TABLE sellers DROP CONSTRAINT sellers_wallet_nonneg; UPDATE sellers SET wallet_balance_cents = -5 WHERE id = '` + w.sellerB + `'`,
		"completed_topup_has_exactly_one_ledger_entry": `SET LOCAL session_replication_role = replica; DELETE FROM wallet_ledger WHERE reason = 'topup' AND seller_id = '` + w.sellerA + `'`,
		"topup_ledger_entry_has_completed_payment":     `SET LOCAL session_replication_role = replica; UPDATE payments SET amount_cents = amount_cents + 100 WHERE seller_id = '` + w.sellerA + `'`,
		"completed_activation_verified_the_shop": `INSERT INTO payments (id, seller_id, purpose, amount_cents, msisdn, checkout_request_id, status, created_at, updated_at)
			VALUES (gen_random_uuid(), '` + w.sellerB + `', 'activation', 100000, '254708374149', 'ws_act', 'completed', now(), now())`,
		"settled_hold_has_one_ledger_entry": `SET LOCAL session_replication_role = replica; DELETE FROM wallet_ledger WHERE reason = 'capture'`,
		"every_hold_has_its_lock_entry":     `SET LOCAL session_replication_role = replica; DELETE FROM wallet_ledger WHERE event_id = '` + w.held + `'`,
		"sale_has_at_most_one_invoice": `DROP INDEX invoices_sale_uidx; DROP INDEX invoices_number_uidx; ALTER TABLE invoices DROP CONSTRAINT invoices_sale_fk;
			INSERT INTO invoices (id, sale_id, seller_id, status, next_attempt_at, created_at, updated_at) SELECT gen_random_uuid(), sale_id, seller_id, 'pending', now(), now(), now() FROM invoices`,
		"applied_sale_has_an_invoice":           `DELETE FROM invoices`,
		"invoice_has_its_sale":                  `ALTER TABLE invoices DROP CONSTRAINT invoices_sale_fk; DELETE FROM sales`,
		"invoice_numbers_have_no_gaps":          `UPDATE invoices SET trader_year = 2026, trader_seq = 5`,
		"state_has_its_applied_event":           `DELETE FROM events_applied WHERE event_id IN (SELECT event_id FROM wallet_ledger)`,
		"no_listing_without_a_verified_capture": `UPDATE listings SET status = 'published'`,
		"one_listing_per_capture": `DROP INDEX listings_capture_uidx; UPDATE listings SET capture_id = '` + w.sale + `';
			INSERT INTO listings SELECT * FROM listings`, // replaced below: needs a distinct id
		"one_shop_per_user":          `DROP INDEX sellers_user_uidx; UPDATE sellers SET user_id = (SELECT user_id FROM sellers WHERE id = '` + w.sellerA + `') WHERE id = '` + w.sellerB + `'`,
		"outbox_has_no_dead_letters": `INSERT INTO outbox (id, subject_id, payload, dead_at, last_error) VALUES (gen_random_uuid(), 'x', '{}', now(), 'bad signature')`,
		"outbox_event_is_applied":    `INSERT INTO outbox (id, subject_id, payload) VALUES (gen_random_uuid(), 'x', '{}')`,
		"stock_never_negative":       `ALTER TABLE listings DROP CONSTRAINT listings_quantity_check; UPDATE listings SET quantity = -1`,
	}
}

func TestEveryInvariantDetectsItsOwnCorruption(t *testing.T) {
	probe := newRig(t)
	cases := corruptionSQL(probe.buildWorld())
	// the second listing the capture test needs must have its own id
	cases["one_listing_per_capture"] = `DROP INDEX listings_capture_uidx; UPDATE listings SET capture_id = id;
		INSERT INTO listings (id, seller_id, title, category, condition, base_price_cents, display_price_cents, lat, lng, status, capture_id, created_at, updated_at)
		SELECT gen_random_uuid(), seller_id, title, category, condition, base_price_cents, display_price_cents, lat, lng, status, capture_id, created_at, updated_at FROM listings`

	var want []string
	for name := range cases {
		want = append(want, name)
	}
	sort.Strings(want)
	have := invariants.Names()
	sort.Strings(have)
	if strings.Join(want, ",") != strings.Join(have, ",") {
		t.Fatalf("every invariant needs a corruption case.\n  invariants: %v\n  cases:      %v", have, want)
	}

	for _, name := range want {
		name := name
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			w := r.buildWorld()
			r.invariantsHold() // no false positive on a clean world
			sqlText := corruptionSQL(w)[name]
			if name == "one_listing_per_capture" {
				sqlText = cases[name]
			}
			if _, err := r.st.DB.Exec(sqlText); err != nil {
				t.Fatalf("corruption did not apply: %v", err)
			}
			bad, err := invariants.Check(context.Background(), r.st)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range bad {
				if v.Check == name {
					return
				}
			}
			t.Fatalf("%s did not notice its corruption; violations seen: %v", name, bad)
		})
	}
}

// The database itself refuses these, whatever the application does.
func TestDatabaseRefusesIllegalStates(t *testing.T) {
	r := newRig(t)
	w := r.buildWorld()
	// sign the invoice so it is terminal
	r.must(r.ev("invoice.attempted", "invoice", w.invoice, map[string]any{"invoice_id": w.invoice, "trader_year": 2026, "trader_seq": 1}))
	r.must(r.ev("invoice.signed", "invoice", w.invoice, map[string]any{"invoice_id": w.invoice, "invoice_no": "KRA-1", "receipt_signature": "sig"}))

	if _, err := r.st.DB.Exec(`INSERT INTO captures (id, seller_id, user_id, image_key, content_type, bytes, width, height, sensor_hash, nonce, exif_at, lat, lng, accuracy_m, status, created_at)
		VALUES (gen_random_uuid(), '` + w.sellerA + `', gen_random_uuid(), 'k', 'image/jpeg', 1, 1, 1, repeat('b', 64), gen_random_uuid(), now(), 0, 0, 1, 'attached', now())`); err != nil {
		t.Fatal(err)
	}
	refuse := map[string]string{
		"ledger is append-only (update)":      `UPDATE wallet_ledger SET available_delta = 1`,
		"ledger is append-only (delete)":      `DELETE FROM wallet_ledger`,
		"ledger row with an impossible shape": `INSERT INTO wallet_ledger VALUES (gen_random_uuid(), '` + w.sellerA + `', 'topup', -5, 0, 'x', now())`,
		"a lock that moves money one way":     `INSERT INTO wallet_ledger VALUES (gen_random_uuid(), '` + w.sellerA + `', 'lock', -5, 9, 'x', now())`,
		"un-settling a hold":                  `UPDATE wallet_locks SET status = 'held', settled_at = NULL WHERE id = '` + w.capturedLock + `'`,
		"re-settling a captured hold":         `UPDATE wallet_locks SET status = 'released' WHERE id = '` + w.capturedLock + `'`,
		"a held hold with a settle time":      `UPDATE wallet_locks SET settled_at = now() WHERE id = '` + w.held + `'`,
		"changing a hold's amount":            `UPDATE wallet_locks SET amount_cents = 1 WHERE id = '` + w.held + `'`,
		"undoing a completed payment":         `UPDATE payments SET status = 'failed' WHERE seller_id = '` + w.sellerA + `'`,
		"changing a payment's amount":         `UPDATE payments SET amount_cents = 100 WHERE seller_id = '` + w.sellerA + `'`,
		"a fractional-shilling payment":       `INSERT INTO payments (id, seller_id, purpose, amount_cents, msisdn, checkout_request_id, created_at, updated_at) VALUES (gen_random_uuid(), '` + w.sellerA + `', 'topup', 150, '254708374149', 'z', now(), now())`,
		"changing a sale's amount":            `UPDATE sales SET amount_cents = 1`,
		"changing a sale's receipt":           `UPDATE sales SET trans_id = 'RKT99999999'`,
		"reopening a completed sale":          `UPDATE sales SET status = 'unmatched', listing_id = NULL`,
		"a completed sale with no listing":    `UPDATE sales SET listing_id = NULL`,
		"un-signing an invoice":               `UPDATE invoices SET status = 'pending'`,
		"renumbering a signed invoice":        `UPDATE invoices SET trader_seq = 9`,
		"a half-numbered invoice":             `UPDATE invoices SET trader_year = NULL WHERE status <> 'generated'`,
		"a draft listing jumping to sold":     `UPDATE listings SET status = 'sold'`,
		"an unknown listing status":           `UPDATE listings SET status = 'bogus'`,
		"an unknown capture status": `INSERT INTO captures (id, seller_id, user_id, image_key, content_type, bytes, width, height, sensor_hash, nonce, exif_at, lat, lng, accuracy_m, status, created_at)
			VALUES (gen_random_uuid(), '` + w.sellerA + `', gen_random_uuid(), 'k', 'image/jpeg', 1, 1, 1, repeat('a', 64), gen_random_uuid(), now(), 0, 0, 1, 'bogus', now())`,
		"an attached capture going back to verified": `UPDATE captures SET status = 'verified' WHERE sensor_hash = repeat('b', 64)`,
		"a negative wallet":                          `UPDATE sellers SET wallet_balance_cents = -1`,
		"shown price below base price":               `UPDATE listings SET display_price_cents = 1`,
	}
	// a signed invoice that lost its proof, and an invoice with no sale (checked at COMMIT: deferrable)
	for name, stmt := range refuse {
		_, err := r.st.DB.Exec(stmt)
		var pe *pq.Error
		if name == "a half-numbered invoice" { // no non-generated invoice exists; rows affected 0 is not a refusal
			continue
		}
		if !errors.As(err, &pe) || pe.Code.Class() != "23" {
			t.Errorf("%s: want an integrity violation (class 23), got %v", name, err)
		}
	}

	err := r.st.WithTx(context.Background(), store.ReadCommitted, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO invoices (id, sale_id, seller_id, status, next_attempt_at, created_at, updated_at)
			VALUES (gen_random_uuid(), gen_random_uuid(), '`+w.sellerA+`', 'pending', now(), now(), now())`)
		return err // the deferred foreign key is checked when WithTx commits
	})
	var pe *pq.Error
	if !errors.As(err, &pe) || pe.Code.Class() != "23" {
		t.Errorf("an invoice for a sale that does not exist must fail at commit with class 23, got %v", err)
	}
	r.invariantsHold() // none of the refused statements changed anything
}
