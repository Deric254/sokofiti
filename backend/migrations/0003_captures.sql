-- Accepted live-camera captures. A capture becomes part of a listing's proof chain (Week 5).
-- sensor_hash and nonce are unique: one photo can never back two captures, and a nonce can never be reused.

CREATE TABLE IF NOT EXISTS captures (
    id           UUID PRIMARY KEY,
    seller_id    UUID NOT NULL,
    user_id      UUID NOT NULL,
    image_key    TEXT NOT NULL,
    content_type TEXT NOT NULL,
    bytes        INT NOT NULL CHECK (bytes > 0),
    width        INT NOT NULL CHECK (width > 0),
    height       INT NOT NULL CHECK (height > 0),
    sensor_hash  TEXT NOT NULL CHECK (length(sensor_hash) = 64),
    nonce        UUID NOT NULL,
    exif_at      TIMESTAMPTZ NOT NULL,
    lat          DOUBLE PRECISION NOT NULL,
    lng          DOUBLE PRECISION NOT NULL,
    accuracy_m   DOUBLE PRECISION NOT NULL,
    proof        JSONB NOT NULL DEFAULT '{}',
    status       TEXT NOT NULL DEFAULT 'accepted' CHECK (status IN ('accepted', 'attached', 'rejected')),
    created_at   TIMESTAMPTZ NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS captures_sensor_hash_uidx ON captures (sensor_hash);
CREATE UNIQUE INDEX IF NOT EXISTS captures_nonce_uidx ON captures (nonce);
CREATE INDEX IF NOT EXISTS captures_seller_idx ON captures (seller_id, created_at);
