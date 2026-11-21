-- Week 9: seller wallet (spec 1.10) and M-Pesa STK Push payments (spec 1.9 / MPESA_INTEGRATION).
--
-- The wallet's source of truth is wallet_ledger, an append-only log of movements. sellers.wallet_balance_cents
-- (spendable) and sellers.locked_balance_cents (held for pending deals) are recomputed from it by the
-- materializer in the same transaction that appends a row, never mutated directly. The checks below are a
-- backstop: the reducer already refuses any movement that would take either balance below zero.
ALTER TABLE sellers DROP CONSTRAINT IF EXISTS sellers_wallet_nonneg;
ALTER TABLE sellers ADD CONSTRAINT sellers_wallet_nonneg CHECK (wallet_balance_cents >= 0 AND locked_balance_cents >= 0);

CREATE TABLE IF NOT EXISTS wallet_ledger (
    event_id        UUID PRIMARY KEY,
    seller_id       UUID NOT NULL,
    reason          TEXT NOT NULL CHECK (reason IN ('topup', 'lock', 'capture', 'release', 'refund', 'boost_purchase')),
    available_delta BIGINT NOT NULL,
    locked_delta    BIGINT NOT NULL,
    ref             TEXT NOT NULL DEFAULT '', -- payment id for a top-up, lock id for a capture or release, lead id for a lock
    at              TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS wallet_ledger_seller_idx ON wallet_ledger (seller_id, at DESC, event_id DESC);
-- A payment credits the wallet at most once, however many times its completion is delivered or re-emitted.
CREATE UNIQUE INDEX IF NOT EXISTS wallet_ledger_topup_uidx ON wallet_ledger (ref) WHERE reason = 'topup';

-- One row per lead-fee hold. id is the id of the wallet.lock event.
CREATE TABLE IF NOT EXISTS wallet_locks (
    id           UUID PRIMARY KEY,
    seller_id    UUID NOT NULL,
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    ref          TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'held' CHECK (status IN ('held', 'captured', 'released')),
    locked_at    TIMESTAMPTZ NOT NULL,
    settled_at   TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS wallet_locks_held_idx ON wallet_locks (locked_at) WHERE status = 'held';
CREATE UNIQUE INDEX IF NOT EXISTS wallet_locks_ref_uidx ON wallet_locks (seller_id, ref) WHERE ref <> '';

-- STK Push payments the platform started (wallet top-ups and the shop activation fee). trans_id is the
-- M-Pesa receipt number and is unknown until the callback, so unlike the spec's draft it may be NULL.
CREATE TABLE IF NOT EXISTS payments (
    id                  UUID PRIMARY KEY,
    seller_id           UUID NOT NULL,
    purpose             TEXT NOT NULL CHECK (purpose IN ('topup', 'activation')),
    amount_cents        BIGINT NOT NULL CHECK (amount_cents > 0),
    msisdn              TEXT NOT NULL,
    checkout_request_id TEXT NOT NULL,
    merchant_request_id TEXT NOT NULL DEFAULT '',
    trans_id            TEXT,
    status              TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'completed', 'failed')),
    failure_reason      TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS payments_checkout_uidx ON payments (checkout_request_id);
CREATE UNIQUE INDEX IF NOT EXISTS payments_trans_uidx ON payments (trans_id) WHERE trans_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS payments_seller_idx ON payments (seller_id, created_at DESC);
CREATE INDEX IF NOT EXISTS payments_pending_idx ON payments (created_at) WHERE status = 'pending';

-- M-Pesa told us about a payment we cannot attach to anything (unknown checkout id, wrong amount).
-- Money may have moved, so each one is kept for a person to resolve.
CREATE TABLE IF NOT EXISTS unmatched_payments (
    event_id            UUID PRIMARY KEY,
    checkout_request_id TEXT NOT NULL,
    reason              TEXT NOT NULL,
    result_code         INT,
    trans_id            TEXT,
    amount_cents        BIGINT,
    msisdn              TEXT,
    at                  TIMESTAMPTZ NOT NULL
);
