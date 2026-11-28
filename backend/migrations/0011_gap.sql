-- Week 11: the supply-demand gap engine (spec 4.2 / C4).
--
-- gap_snapshots is derived and rebuildable: every 15 minutes the scheduler computes, per (area, category,
-- price bracket), the demand (searches + right swipes + deal requests over 7 days) and the supply (live
-- listings) and records the rows worth keeping, for trend analysis. gap_alerts are state: they are opened
-- and resolved by events (gap.alert_triggered, gap.alert_resolved) so other consumers can act on them.
CREATE TABLE IF NOT EXISTS gap_snapshots (
    computed_at   TIMESTAMPTZ NOT NULL,
    area          TEXT NOT NULL,
    category      TEXT NOT NULL,
    price_bracket TEXT NOT NULL,
    searches      INT NOT NULL,
    swipes        INT NOT NULL,
    intents       INT NOT NULL,
    supply        INT NOT NULL,
    demand        INT NOT NULL,
    gap_index     DOUBLE PRECISION NOT NULL,
    trend         TEXT NOT NULL CHECK (trend IN ('increasing', 'stable', 'decreasing')),
    PRIMARY KEY (computed_at, area, category, price_bracket)
);
CREATE INDEX IF NOT EXISTS gap_snapshots_key_idx ON gap_snapshots (area, category, price_bracket, computed_at DESC);

CREATE TABLE IF NOT EXISTS gap_alerts (
    id             UUID PRIMARY KEY,
    area           TEXT NOT NULL,
    category       TEXT NOT NULL,
    price_bracket  TEXT NOT NULL,
    status         TEXT NOT NULL CHECK (status IN ('open', 'resolved')),
    demand         INT NOT NULL,
    supply         INT NOT NULL,
    gap_index      DOUBLE PRECISION NOT NULL,
    trend          TEXT NOT NULL,
    recommendation TEXT NOT NULL,
    opened_at      TIMESTAMPTZ NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL,
    resolved_at    TIMESTAMPTZ
);
-- at most one open alert per (area, category, bracket)
CREATE UNIQUE INDEX IF NOT EXISTS gap_alerts_open_uidx ON gap_alerts (area, category, price_bracket) WHERE status = 'open';
CREATE INDEX IF NOT EXISTS gap_alerts_status_idx ON gap_alerts (status, updated_at DESC);
