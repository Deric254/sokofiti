-- Search (Week 7). Requires the PostgreSQL extensions "vector" (pgvector) and "pg_trgm";
-- CockroachDB has both built in. Every statement is idempotent.
--
-- No ANN (HNSW) index on listings.embedding on purpose: every search first restricts to the buyer's
-- radius (spatial index), then ranks the few thousand candidates exactly. An ANN index could not be
-- used with that filter and would only add index syntax that differs between PostgreSQL and CockroachDB.

ALTER TABLE listings ADD COLUMN IF NOT EXISTS embedding       VECTOR(384);
ALTER TABLE listings ADD COLUMN IF NOT EXISTS embedding_model TEXT;  -- vectors from different models are not comparable
ALTER TABLE listings ADD COLUMN IF NOT EXISTS embedding_md5   TEXT;  -- md5 of the text that was embedded, to detect stale vectors

CREATE INDEX IF NOT EXISTS listings_title_trgm_idx ON listings USING GIN (title gin_trgm_ops);
CREATE INDEX IF NOT EXISTS swipes_listing_idx ON swipes (listing_id, at) WHERE action IN ('right', 'up');

-- One row per executed search (spec 3.4). "cell" is the buyer's position rounded to ~1 km and is only
-- recorded when the buyer has granted analytics consent.
CREATE TABLE IF NOT EXISTS search_log (
    id           UUID PRIMARY KEY,
    user_id      UUID NOT NULL,
    query        TEXT NOT NULL,
    parsed       JSONB NOT NULL DEFAULT '{}',
    result_count INT NOT NULL CHECK (result_count >= 0),
    source       TEXT NOT NULL CHECK (source IN ('vector', 'fts', 'none')),
    latency_ms   INT NOT NULL CHECK (latency_ms >= 0),
    cell         TEXT,
    at           TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS search_log_user_idx ON search_log (user_id, at DESC);
CREATE INDEX IF NOT EXISTS search_log_query_idx ON search_log (lower(query), at DESC);
