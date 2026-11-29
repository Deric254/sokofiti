-- Week 13: exactly-once effects.
--
-- outbox: an event is written here in the SAME transaction that applies it to state, so "state changed but
-- the event was never published" cannot happen. A relay publishes rows in seq order and marks them sent;
-- a crash between publish and mark re-publishes, and the consumer dedupes on the event id (the idempotency
-- key), so the effect still happens once. payload is the signed wire event.
CREATE TABLE IF NOT EXISTS outbox (
    seq        BIGSERIAL PRIMARY KEY,
    id         UUID NOT NULL,
    subject_id TEXT NOT NULL,
    payload    BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    sent_at    TIMESTAMPTZ,
    dead_at    TIMESTAMPTZ, -- ingest permanently refused it: a bug, never retried, reported by sokotool invariants
    attempts   INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    CHECK (octet_length(payload) BETWEEN 2 AND 65536),
    CHECK (sent_at IS NULL OR dead_at IS NULL)
);
CREATE UNIQUE INDEX IF NOT EXISTS outbox_id_uidx ON outbox (id);
CREATE INDEX IF NOT EXISTS outbox_unsent_idx ON outbox (seq) WHERE sent_at IS NULL AND dead_at IS NULL;

-- idempotency_keys: a client-supplied Idempotency-Key makes a write safe to retry. The first request with a
-- key reserves it (UNIQUE), runs once, and stores its response; a replay returns that response and runs
-- nothing. request_hash catches a key reused for a different request.
CREATE TABLE IF NOT EXISTS idempotency_keys (
    scope        TEXT NOT NULL,
    key          TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    state        TEXT NOT NULL DEFAULT 'in_progress' CHECK (state IN ('in_progress', 'done')),
    status       INT,
    content_type TEXT NOT NULL DEFAULT '',
    body         BYTEA,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, key),
    CHECK ((state = 'done') = (status IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idempotency_keys_created_idx ON idempotency_keys (created_at);
