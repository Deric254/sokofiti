# The ClickHouse analytics writer (Week 11)

`cmd/analytics` (compose service `analytics`, health on `:8085`) copies the event log into ClickHouse for the dashboards and, later, the data products. It is a plain consumer of the events topic with its own consumer group (`analytics`), at-least-once like every consumer here, with its own dead-letter topic.

## What is written, and what never is

One row per event: `event_id`, `type`, `occurred_at`, `actor_role`, `subject_type`, `subject_id`, `props`. `props` is a small JSON object built **only from an explicit allowlist of scalar fields per event type** (strings of at most 120 characters, numbers, booleans); nothing else in a payload is copied. A new event type is envelope-only until someone deliberately allowlists fields.

| Event | Props copied |
|---|---|
| `search.executed` | `result_count`, `source`, `latency_ms`, `parsed.category`, `parsed.subcategory`, `cell` (the ~1 km cell, present only with analytics consent) |
| `sale.recorded` | `amount_cents` |
| `payment.completed` / `payment.failed` | `purpose` / `result_code` |
| `discount.unlocked` | `saved_cents`, `listing_id` |
| `wallet.lock` | `amount_cents` |
| `gap.alert_triggered` | `area`, `category`, `price_bracket`, `demand`, `supply`, `gap_index`, `trend` |
| everything else | none |

**Never copied** (tests assert it): phone numbers, email addresses, payer names and phone numbers, the discount form's profile, search text and the parser's free-text fields, listing titles and descriptions, KRA PINs, till numbers, receipt numbers, shop names.

## The table

Created at startup if missing (`EnsureSchema`):

```sql
CREATE TABLE IF NOT EXISTS sokofiti.events (
  event_id UUID, type LowCardinality(String), occurred_at DateTime64(3, 'UTC'),
  actor_role LowCardinality(String), subject_type LowCardinality(String), subject_id UUID,
  props String, ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
) ENGINE = ReplacingMergeTree(ingested_at) PARTITION BY toYYYYMM(occurred_at) ORDER BY (type, occurred_at, event_id)
```

An event delivered twice has the same sort key, so the duplicates collapse when parts merge (query with `FINAL`, or `argMax`, for exact counts before they do). Rows are inserted over ClickHouse's HTTP interface with `async_insert=1&wait_for_async_insert=1`: ClickHouse batches small inserts itself but answers only after storing them, so the consumer commits only data that is safe. A ClickHouse outage is retried; an unparseable message is dead-lettered.

## Configuration

| Variable | |
|---|---|
| `KAFKA_BROKERS`, `CLICKHOUSE_URL` | required (compose sets `http://clickhouse:8123`) |
| `CLICKHOUSE_USER`, `CLICKHOUSE_PASSWORD` | sent as headers, never in the URL; empty for the unauthenticated dev server |
| `CLICKHOUSE_DATABASE` | default `sokofiti`; must be a plain identifier (it is interpolated into SQL) |
| `EVENTS_TOPIC`, `CONSUMER_GROUP`, `DLQ_TOPIC`, `LISTEN_ADDR` | defaults `events`, `analytics`, `events.analytics.dlq`, `:8085` |

## Not verified, and known gaps

- **Never run against a live ClickHouse or Redpanda.** The client is tested against a fake HTTP server, and the DDL and insert parameters follow ClickHouse's documented HTTP interface, but check them on a real server first (the likeliest differences are the `DateTime64` input format and the async-insert settings of your ClickHouse version).
- **Pseudonymous ids stay.** `subject_id` is a user, seller or listing UUID. Deleting an account erases the Postgres tables but not these rows. They contain no name, phone or email, but they are linkable; decide whether to hash user ids or delete by id before launch (the same gap as the buyer's email in the event log, see DISCOUNT.md).
- Nothing reads from ClickHouse yet: the gap engine and the deficit tracker run on PostgreSQL. The owner dashboards in Week 12 will decide which queries move here.
- No backfill tool: a new consumer group reads whatever the topic's retention still holds.
