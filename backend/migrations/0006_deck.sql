-- Buyer deck (Week 6): geography columns with spatial indexes, swipes, impressions, deck audit.
-- Requires PostGIS on PostgreSQL (CREATE EXTENSION postgis); CockroachDB has spatial types built in.
-- Every statement is idempotent.

ALTER TABLE users    ADD COLUMN IF NOT EXISTS radius_m       INT NOT NULL DEFAULT 2000; -- buyer's browsing radius
ALTER TABLE sellers  ADD COLUMN IF NOT EXISTS location       GEOGRAPHY(POINT, 4326);
ALTER TABLE listings ADD COLUMN IF NOT EXISTS location       GEOGRAPHY(POINT, 4326);
ALTER TABLE listings ADD COLUMN IF NOT EXISTS source         TEXT NOT NULL DEFAULT 'organic'; -- organic | indexed (Week 12)
ALTER TABLE listings ADD COLUMN IF NOT EXISTS boost_amount   DOUBLE PRECISION NOT NULL DEFAULT 0; -- normalised 0..1 (Week 11)
ALTER TABLE listings ADD COLUMN IF NOT EXISTS impressions    INT NOT NULL DEFAULT 0;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS right_swipes   INT NOT NULL DEFAULT 0;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS last_swiped_at TIMESTAMPTZ;

-- Backfill rows created before this migration (a no-op afterwards; drop once every environment has run it).
UPDATE sellers  SET location = ST_SetSRID(ST_MakePoint(lng, lat), 4326)::GEOGRAPHY WHERE location IS NULL;
UPDATE listings SET location = ST_SetSRID(ST_MakePoint(lng, lat), 4326)::GEOGRAPHY WHERE location IS NULL;

CREATE INDEX IF NOT EXISTS listings_location_gix ON listings USING GIST (location);
CREATE INDEX IF NOT EXISTS sellers_location_gix  ON sellers  USING GIST (location);

-- One row per (buyer, listing): the buyer's latest action. Right swipes form the "Interested" list.
CREATE TABLE IF NOT EXISTS swipes (
    buyer_id   UUID NOT NULL,
    listing_id UUID NOT NULL,
    action     TEXT NOT NULL CHECK (action IN ('right', 'left', 'up', 'down')),
    at         TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (buyer_id, listing_id)
);
CREATE INDEX IF NOT EXISTS swipes_interested_idx ON swipes (buyer_id, at DESC) WHERE action = 'right';

-- Every deck assembly, slot by slot (spec 7.1). Holds no buyer location.
CREATE TABLE IF NOT EXISTS deck_audit (
    deck_id       UUID NOT NULL,
    position      INT NOT NULL,
    buyer_id      UUID NOT NULL,
    listing_id    UUID NOT NULL,
    seller_id     UUID NOT NULL,
    slot_type     TEXT NOT NULL CHECK (slot_type IN ('organic', 'global')),
    score         DOUBLE PRECISION NOT NULL,
    boost_applied DOUBLE PRECISION NOT NULL DEFAULT 0,
    new_listing   BOOL NOT NULL DEFAULT false,
    assembled_at  TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (deck_id, position)
);
CREATE INDEX IF NOT EXISTS deck_audit_buyer_idx ON deck_audit (buyer_id, assembled_at DESC);
