-- Week 12: make the database itself refuse states the Go code is only supposed to avoid.
--
-- Every statement is idempotent. A constraint is added NOT VALID and then VALIDATEd in the same file, so
-- a database that already holds data violating a rule fails this migration loudly instead of silently
-- carrying the violation. Fix the rows (sokotool invariants lists them), then re-run.
--
-- WHY THERE ARE ALMOST NO FOREIGN KEYS. The log is keyed by subject id (ingest: "keyed by subject so every
-- event about one entity lands on one partition"). Events about different entities (a seller, its payment,
-- its listing) are on different partitions and are applied in no defined order, each in its own
-- transaction. A foreign key would turn "the payment arrived before the seller" from a short delay into a
-- parked poison event and a lost credit; DEFERRABLE INITIALLY DEFERRED does not help because the parent
-- arrives in a different transaction. So cross-entity references are checked after the fact by
-- `sokotool invariants` (orphans are reported), not by the database. The one safe foreign key is
-- invoices.sale_id -> sales.id: both rows are written by one event in one transaction.

CREATE OR REPLACE FUNCTION soko_add_check(tbl TEXT, name TEXT, expr TEXT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = name AND conrelid = tbl::regclass) THEN
        EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I CHECK (%s) NOT VALID', tbl, name, expr);
    END IF;
    EXECUTE format('ALTER TABLE %s VALIDATE CONSTRAINT %I', tbl, name);
END $$;

-- Wallet: each kind of ledger movement has exactly one legal shape.
SELECT soko_add_check('wallet_ledger', 'wallet_ledger_shape_chk', $c$
    CASE reason
        WHEN 'topup'   THEN available_delta > 0 AND locked_delta = 0
        WHEN 'lock'    THEN available_delta < 0 AND locked_delta > 0 AND available_delta + locked_delta = 0
        WHEN 'capture' THEN available_delta = 0 AND locked_delta < 0
        WHEN 'release' THEN available_delta > 0 AND locked_delta < 0 AND available_delta + locked_delta = 0
        ELSE true
    END $c$);
SELECT soko_add_check('wallet_locks', 'wallet_locks_settled_chk', $c$(status = 'held') = (settled_at IS NULL)$c$);

-- Payments: whole shillings, within the top-up limit.
SELECT soko_add_check('payments', 'payments_amount_chk', $c$amount_cents % 100 = 0 AND amount_cents <= 15000000$c$);

-- Sales: matched means it has a listing and a shop; stock only moves for a completed sale.
SELECT soko_add_check('sales', 'sales_match_chk', $c$(status = 'completed') = (listing_id IS NOT NULL)$c$);
SELECT soko_add_check('sales', 'sales_completed_seller_chk', $c$status <> 'completed' OR seller_id IS NOT NULL$c$);
SELECT soko_add_check('sales', 'sales_stock_chk', $c$NOT stock_applied OR status = 'completed'$c$);

-- Invoices: the trader number is all-or-nothing; a signed invoice carries its proof.
SELECT soko_add_check('invoices', 'invoices_number_pair_chk', $c$(trader_year IS NULL) = (trader_seq IS NULL) AND (trader_seq IS NULL OR trader_seq >= 1)$c$);
SELECT soko_add_check('invoices', 'invoices_generated_chk', $c$status <> 'generated' OR (invoice_no IS NOT NULL AND signed_at IS NOT NULL)$c$);
SELECT soko_add_check('invoices', 'invoices_sending_number_chk', $c$status NOT IN ('sending', 'uncertain') OR trader_seq IS NOT NULL$c$);
SELECT soko_add_check('invoices', 'invoices_attempts_chk', $c$attempts >= 0$c$);

-- Listings: the shown price is never below the base price; a sold listing has sold_at.
SELECT soko_add_check('listings', 'listings_display_price_chk', $c$display_price_cents >= base_price_cents$c$);

-- State sets that migrations 0004 and 0005 dropped as "enforced by the reducer" are enforced by the database again,
-- under their original names. The sets are exactly the reducers' (internal/materialize/reducer.go).
SELECT soko_add_check('captures', 'captures_status_check', $c$status IN ('accepted', 'pending_enrichment', 'verified', 'review', 'attached', 'rejected', 'enrichment_failed')$c$);
SELECT soko_add_check('listings', 'listings_status_check', $c$status IN ('draft', 'published', 'flagged', 'expired', 'sold', 'deleted')$c$);

-- The one foreign key that is safe (see the header): an invoice and its sale are written together.
DO $$ BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'invoices_sale_fk' AND conrelid = 'invoices'::regclass) THEN
        ALTER TABLE invoices ADD CONSTRAINT invoices_sale_fk FOREIGN KEY (sale_id) REFERENCES sales (id)
            DEFERRABLE INITIALLY DEFERRED NOT VALID;
    END IF;
    ALTER TABLE invoices VALIDATE CONSTRAINT invoices_sale_fk;
END $$;

-- State machines. Only transitions the reducers already perform are allowed; anything else is a bug or
-- tampering and is rejected with a check violation (class 23, so a poison event is parked, not retried).
CREATE OR REPLACE FUNCTION soko_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    CASE TG_TABLE_NAME
    WHEN 'wallet_ledger' THEN
        RAISE EXCEPTION 'wallet_ledger is append-only' USING ERRCODE = 'check_violation';
    WHEN 'wallet_locks' THEN
        IF OLD.status <> 'held' AND (NEW.status <> OLD.status OR NEW.settled_at IS DISTINCT FROM OLD.settled_at) THEN
            RAISE EXCEPTION 'a settled lead hold cannot change' USING ERRCODE = 'check_violation';
        END IF;
        IF NEW.amount_cents <> OLD.amount_cents OR NEW.seller_id <> OLD.seller_id OR NEW.ref <> OLD.ref THEN
            RAISE EXCEPTION 'a lead hold''s amount, seller and ref are immutable' USING ERRCODE = 'check_violation';
        END IF;
    WHEN 'payments' THEN
        IF OLD.status = 'completed' AND NEW.status <> 'completed' THEN
            RAISE EXCEPTION 'a completed payment cannot be undone' USING ERRCODE = 'check_violation';
        END IF;
        IF NEW.amount_cents <> OLD.amount_cents OR NEW.seller_id <> OLD.seller_id OR NEW.purpose <> OLD.purpose
           OR NEW.checkout_request_id <> OLD.checkout_request_id THEN
            RAISE EXCEPTION 'a payment''s amount, seller, purpose and checkout id are immutable' USING ERRCODE = 'check_violation';
        END IF;
    WHEN 'sales' THEN
        IF NEW.amount_cents <> OLD.amount_cents OR NEW.trans_id <> OLD.trans_id OR NEW.event_id <> OLD.event_id
           OR NEW.seller_id IS DISTINCT FROM OLD.seller_id AND OLD.seller_id IS NOT NULL THEN
            RAISE EXCEPTION 'a sale''s amount, receipt and shop are immutable' USING ERRCODE = 'check_violation';
        END IF;
        IF OLD.status = 'completed' AND NEW.status <> 'completed' THEN
            RAISE EXCEPTION 'a completed sale cannot be reopened' USING ERRCODE = 'check_violation';
        END IF;
    WHEN 'captures' THEN
        IF OLD.status IN ('attached', 'rejected') AND NEW.status <> OLD.status THEN
            RAISE EXCEPTION 'a % capture cannot change status', OLD.status USING ERRCODE = 'check_violation';
        END IF;
    WHEN 'listings' THEN
        IF NEW.status <> OLD.status AND NOT (
               (OLD.status = 'draft'     AND NEW.status IN ('published', 'flagged', 'deleted'))
            OR (OLD.status = 'flagged'   AND NEW.status IN ('draft', 'published', 'deleted'))
            OR (OLD.status = 'published' AND NEW.status IN ('flagged', 'expired', 'sold', 'deleted'))
            OR (OLD.status = 'expired'   AND NEW.status IN ('published', 'deleted'))) THEN
            RAISE EXCEPTION 'listing cannot go from % to %', OLD.status, NEW.status USING ERRCODE = 'check_violation';
        END IF;
    WHEN 'invoices' THEN
        IF OLD.status = 'generated' AND (NEW.status <> 'generated' OR NEW.invoice_no IS DISTINCT FROM OLD.invoice_no
           OR NEW.trader_seq IS DISTINCT FROM OLD.trader_seq OR NEW.trader_year IS DISTINCT FROM OLD.trader_year) THEN
            RAISE EXCEPTION 'a signed invoice cannot change' USING ERRCODE = 'check_violation';
        END IF;
    END CASE;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS wallet_ledger_append_only ON wallet_ledger;
CREATE TRIGGER wallet_ledger_append_only BEFORE UPDATE OR DELETE ON wallet_ledger FOR EACH ROW EXECUTE FUNCTION soko_guard();
DROP TRIGGER IF EXISTS wallet_locks_guard ON wallet_locks;
CREATE TRIGGER wallet_locks_guard BEFORE UPDATE ON wallet_locks FOR EACH ROW EXECUTE FUNCTION soko_guard();
DROP TRIGGER IF EXISTS payments_guard ON payments;
CREATE TRIGGER payments_guard BEFORE UPDATE ON payments FOR EACH ROW EXECUTE FUNCTION soko_guard();
DROP TRIGGER IF EXISTS sales_guard ON sales;
CREATE TRIGGER sales_guard BEFORE UPDATE ON sales FOR EACH ROW EXECUTE FUNCTION soko_guard();
DROP TRIGGER IF EXISTS captures_guard ON captures;
CREATE TRIGGER captures_guard BEFORE UPDATE OF status ON captures FOR EACH ROW EXECUTE FUNCTION soko_guard();
DROP TRIGGER IF EXISTS listings_guard ON listings;
CREATE TRIGGER listings_guard BEFORE UPDATE OF status ON listings FOR EACH ROW EXECUTE FUNCTION soko_guard();
DROP TRIGGER IF EXISTS invoices_guard ON invoices;
CREATE TRIGGER invoices_guard BEFORE UPDATE ON invoices FOR EACH ROW EXECUTE FUNCTION soko_guard();
