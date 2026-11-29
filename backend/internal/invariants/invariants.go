// Package invariants checks, against a live database, the rules that must hold after every committed
// transaction: money adds up, nothing is double-counted, and every effect has its cause. It is read-only,
// runs in one SERIALIZABLE READ ONLY snapshot (so a concurrent writer cannot make it see a torn state),
// and is run by `sokotool invariants` (nightly and in the smoke job) and by the ACID test suite.
//
// Run it when the system is quiet. Two checks can flag a transient state while work is in flight and are
// marked below; every other check is true at every instant.
package invariants

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/dericbi/sokofiti/backend/internal/store"
)

// Violation is one broken rule with enough detail to find the rows.
type Violation struct {
	Check  string
	Detail string
}

func (v Violation) String() string { return v.Check + ": " + v.Detail }

type check struct {
	name string
	sql  string // returns rows of (detail TEXT); no rows means the rule holds
}

const limit = 20 // violations reported per check

var checks = []check{
	{"ledger_equals_balances", `
		SELECT format('seller %s: balance %s/%s but ledger sums to %s/%s', s.id, s.wallet_balance_cents, s.locked_balance_cents,
		              COALESCE(l.a, 0), COALESCE(l.l, 0))
		FROM sellers s
		LEFT JOIN (SELECT seller_id, sum(available_delta) a, sum(locked_delta) l FROM wallet_ledger GROUP BY seller_id) l ON l.seller_id = s.id
		WHERE s.wallet_balance_cents <> COALESCE(l.a, 0) OR s.locked_balance_cents <> COALESCE(l.l, 0)`},
	{"ledger_has_seller", `
		SELECT format('ledger entries for unknown seller %s (%s rows)', seller_id, count(*))
		FROM wallet_ledger WHERE seller_id NOT IN (SELECT id FROM sellers) GROUP BY seller_id`},
	{"locked_equals_held_leads", `
		SELECT format('seller %s: locked balance %s but held leads total %s', s.id, s.locked_balance_cents, COALESCE(h.t, 0))
		FROM sellers s
		LEFT JOIN (SELECT seller_id, sum(amount_cents) t FROM wallet_locks WHERE status = 'held' GROUP BY seller_id) h ON h.seller_id = s.id
		WHERE s.locked_balance_cents <> COALESCE(h.t, 0)`},
	{"no_negative_balances", `
		SELECT format('seller %s: %s available, %s locked', id, wallet_balance_cents, locked_balance_cents)
		FROM sellers WHERE wallet_balance_cents < 0 OR locked_balance_cents < 0`},
	{"completed_topup_has_exactly_one_ledger_entry", `
		SELECT format('payment %s completed (%s) with %s ledger entries', p.id, p.amount_cents,
		       (SELECT count(*) FROM wallet_ledger w WHERE w.reason = 'topup' AND w.ref = p.id::TEXT))
		FROM payments p WHERE p.purpose = 'topup' AND p.status = 'completed'
		  AND (SELECT count(*) FROM wallet_ledger w WHERE w.reason = 'topup' AND w.ref = p.id::TEXT) <> 1`},
	{"topup_ledger_entry_has_completed_payment", `
		SELECT format('ledger entry %s credits %s for payment %s which is not a completed top-up', w.event_id, w.available_delta, w.ref)
		FROM wallet_ledger w WHERE w.reason = 'topup'
		  AND NOT EXISTS (SELECT 1 FROM payments p WHERE p.id::TEXT = w.ref AND p.purpose = 'topup' AND p.status = 'completed' AND p.amount_cents = w.available_delta)`},
	{"completed_activation_verified_the_shop", `
		SELECT format('payment %s completed but seller %s is still pending', p.id, p.seller_id)
		FROM payments p JOIN sellers s ON s.id = p.seller_id
		WHERE p.purpose = 'activation' AND p.status = 'completed' AND s.status = 'pending'`},
	{"settled_hold_has_one_ledger_entry", `
		SELECT format('lead hold %s is %s with %s settlement entries', l.id, l.status,
		       (SELECT count(*) FROM wallet_ledger w WHERE w.ref = l.id::TEXT AND w.reason IN ('capture', 'release')))
		FROM wallet_locks l
		WHERE (SELECT count(*) FROM wallet_ledger w WHERE w.ref = l.id::TEXT AND w.reason IN ('capture', 'release'))
		      <> CASE WHEN l.status = 'held' THEN 0 ELSE 1 END`},
	{"every_hold_has_its_lock_entry", `
		SELECT format('lead hold %s has no lock ledger entry', l.id)
		FROM wallet_locks l WHERE NOT EXISTS (SELECT 1 FROM wallet_ledger w WHERE w.event_id = l.id AND w.reason = 'lock')`},
	{"sale_has_at_most_one_invoice", `
		SELECT format('sale %s has %s invoices', sale_id, count(*)) FROM invoices GROUP BY sale_id HAVING count(*) > 1`},
	{"applied_sale_has_an_invoice", `
		SELECT format('sale %s is completed and applied but has no invoice', s.id)
		FROM sales s WHERE s.status = 'completed' AND s.stock_applied AND s.seller_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM invoices i WHERE i.sale_id = s.id)`},
	{"invoice_has_its_sale", `
		SELECT format('invoice %s points at missing sale %s', i.id, i.sale_id)
		FROM invoices i WHERE NOT EXISTS (SELECT 1 FROM sales s WHERE s.id = i.sale_id)`},
	// Transient while a lower number is released and a higher one is in flight: run when quiet.
	{"invoice_numbers_have_no_gaps", `
		SELECT format('seller %s year %s: numbers %s..%s but %s of them', seller_id, trader_year, min(trader_seq), max(trader_seq), count(*))
		FROM invoices WHERE trader_seq IS NOT NULL
		GROUP BY seller_id, trader_year HAVING min(trader_seq) <> 1 OR max(trader_seq) <> count(*)`},
	{"state_has_its_applied_event", `
		SELECT format('%s %s has no events_applied row', t, id) FROM (
		    SELECT 'wallet_ledger' t, event_id::TEXT id FROM wallet_ledger WHERE event_id NOT IN (SELECT event_id FROM events_applied)
		    UNION ALL SELECT 'sales', event_id::TEXT FROM sales WHERE event_id NOT IN (SELECT event_id FROM events_applied)
		    UNION ALL SELECT 'unmatched_payments', event_id::TEXT FROM unmatched_payments WHERE event_id NOT IN (SELECT event_id FROM events_applied)
		) x`},
	{"no_listing_without_a_verified_capture", `
		SELECT format('listing %s is %s but its capture is %s', l.id, l.status, COALESCE(c.status, 'missing'))
		FROM listings l LEFT JOIN captures c ON c.id = l.capture_id
		WHERE l.status IN ('published', 'sold') AND (c.id IS NULL OR c.status <> 'attached')`},
	{"one_listing_per_capture", `
		SELECT format('capture %s backs %s listings', capture_id, count(*)) FROM listings WHERE capture_id IS NOT NULL GROUP BY capture_id HAVING count(*) > 1`},
	{"one_shop_per_user", `
		SELECT format('user %s has %s shops', user_id, count(*)) FROM sellers GROUP BY user_id HAVING count(*) > 1`},
	{"outbox_has_no_dead_letters", `
		SELECT format('event %s (%s) was refused by ingest and parked: %s', id, subject_id, last_error) FROM outbox WHERE dead_at IS NOT NULL`},
	{"outbox_event_is_applied", `
		SELECT format('outbox event %s has no events_applied row (published but never applied)', id)
		FROM outbox WHERE id NOT IN (SELECT event_id FROM events_applied)`},
	{"stock_never_negative", `
		SELECT format('listing %s has quantity %s', id, quantity) FROM listings WHERE quantity < 0`},
}

// Names lists every check, for tests and docs.
func Names() []string {
	out := make([]string, len(checks))
	for i, c := range checks {
		out[i] = c.name
	}
	return out
}

// Check runs every invariant in one consistent snapshot and returns what is broken (nil means all hold).
func Check(ctx context.Context, st *store.Store) ([]Violation, error) {
	var out []Violation
	err := st.WithTx(ctx, store.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true}, func(ctx context.Context, tx *sql.Tx) error {
		out = out[:0]
		for _, c := range checks {
			rows, err := tx.QueryContext(ctx, c.sql+fmt.Sprintf(" LIMIT %d", limit))
			if err != nil {
				return fmt.Errorf("invariant %s: %w", c.name, err)
			}
			for rows.Next() {
				var d string
				if err := rows.Scan(&d); err != nil {
					rows.Close()
					return err
				}
				out = append(out, Violation{c.name, d})
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
		return nil
	})
	return out, err
}
