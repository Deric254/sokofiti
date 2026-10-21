-- Consent: an append-only audit trail plus the current state per purpose.
-- Retained after account deletion as a legal record; it holds only the user id, never PII.

CREATE TABLE IF NOT EXISTS consent_log (
    event_id UUID PRIMARY KEY,
    user_id  UUID NOT NULL,
    purpose  TEXT NOT NULL,
    version  TEXT NOT NULL DEFAULT '',
    granted  BOOL NOT NULL,
    at       TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS consent_log_user_idx ON consent_log (user_id, at);

CREATE TABLE IF NOT EXISTS consents (
    user_id    UUID NOT NULL,
    purpose    TEXT NOT NULL,
    granted    BOOL NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (user_id, purpose)
);
