-- Derived state. Rebuildable at any time by replaying the event log.
-- No foreign keys: partitions are per-subject, so cross-entity ordering is eventual.

CREATE TABLE IF NOT EXISTS events_applied (
    event_id   UUID PRIMARY KEY,
    event_type TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS users (
    id                 UUID PRIMARY KEY,
    phone_e164         TEXT UNIQUE,
    display_name       TEXT,
    consumer_needs     JSONB NOT NULL DEFAULT '[]',
    is_premium         BOOL NOT NULL DEFAULT false,
    premium_expires_at TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL,
    deleted_at         TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS sellers (
    id                   UUID PRIMARY KEY,
    user_id              UUID NOT NULL,
    shop_name            TEXT NOT NULL,
    lat                  DOUBLE PRECISION NOT NULL,
    lng                  DOUBLE PRECISION NOT NULL,
    radius_m             INT NOT NULL DEFAULT 2000 CHECK (radius_m IN (500, 1000, 2000, 5000)),
    status               TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'verified', 'suspended')),
    wallet_balance_cents BIGINT NOT NULL DEFAULT 0,
    locked_balance_cents BIGINT NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL,
    updated_at           TIMESTAMPTZ NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS sellers_user_uidx ON sellers (user_id); -- one shop per user

CREATE TABLE IF NOT EXISTS listings (
    id                  UUID PRIMARY KEY,
    seller_id           UUID NOT NULL,
    title               TEXT NOT NULL,
    description         TEXT NOT NULL DEFAULT '',
    category            TEXT NOT NULL,
    subcategory         TEXT NOT NULL DEFAULT '',
    condition           TEXT NOT NULL CHECK (condition IN ('new', 'used_like_new', 'used_good', 'used_fair')),
    base_price_cents    BIGINT NOT NULL CHECK (base_price_cents > 0),
    markup_percent      NUMERIC(5, 2) NOT NULL DEFAULT 10.0 CHECK (markup_percent BETWEEN 5 AND 20),
    display_price_cents BIGINT NOT NULL,
    lat                 DOUBLE PRECISION NOT NULL,
    lng                 DOUBLE PRECISION NOT NULL,
    status              TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'published', 'flagged', 'expired', 'sold')),
    proof_chain         JSONB NOT NULL DEFAULT '{}',
    created_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL,
    published_at        TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS listings_seller_idx ON listings (seller_id);
CREATE INDEX IF NOT EXISTS listings_status_category_idx ON listings (status, category);
