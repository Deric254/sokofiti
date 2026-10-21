-- Listing lifecycle (Week 5). Every statement is idempotent.
-- The status set is enforced by the reducer, so the Week 1 CHECK is dropped (it lacks 'deleted').

ALTER TABLE listings DROP CONSTRAINT IF EXISTS listings_status_check;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS capture_id       UUID;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS public_image_key TEXT;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS expires_at       TIMESTAMPTZ;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS sold_at          TIMESTAMPTZ;
ALTER TABLE listings ADD COLUMN IF NOT EXISTS flag_reason      TEXT;

-- one photo backs at most one listing
CREATE UNIQUE INDEX IF NOT EXISTS listings_capture_uidx ON listings (capture_id) WHERE capture_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS listings_expiry_idx ON listings (expires_at) WHERE status = 'published';
CREATE INDEX IF NOT EXISTS listings_seller_status_idx ON listings (seller_id, status, created_at DESC);
