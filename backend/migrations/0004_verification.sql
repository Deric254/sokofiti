-- Verification results for captures (Week 4). Every statement is idempotent.
-- The status set is enforced by the reducer, so the Week 3 CHECK is dropped rather than rewritten.

ALTER TABLE captures DROP CONSTRAINT IF EXISTS captures_status_check;
ALTER TABLE captures ADD COLUMN IF NOT EXISTS verification  JSONB NOT NULL DEFAULT '{}';
ALTER TABLE captures ADD COLUMN IF NOT EXISTS enrichment    JSONB;
ALTER TABLE captures ADD COLUMN IF NOT EXISTS reasons       JSONB NOT NULL DEFAULT '[]';
ALTER TABLE captures ADD COLUMN IF NOT EXISTS attempts      INT NOT NULL DEFAULT 0;
ALTER TABLE captures ADD COLUMN IF NOT EXISTS next_retry_at TIMESTAMPTZ;
ALTER TABLE captures ADD COLUMN IF NOT EXISTS verified_at   TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS captures_pending_idx ON captures (next_retry_at) WHERE status = 'pending_enrichment';
