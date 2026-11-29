# ACID: what the system guarantees, and the test that proves each guarantee

One system of record: **PostgreSQL 16** (PostGIS, pgvector, pg_trgm). CockroachDB was removed; it had never run these migrations.
The ACID suite lives in `backend/internal/acid` (plus `internal/store` and `migrations`). Run it with `make acid`. Everything in
it runs against real PostgreSQL with the race detector, with no mocks, and each test lives in its own schema.

## The write path

```
command ──▶ Emitter.Emit ──▶ ONE transaction ──────────────────────────────┐
             sign event      1. events_applied  (dedupe row, PK = event id)   │ commit = all of it or none of it
                             2. outbox          (the event, waiting to publish)│
                             3. state changes   (the reducers' SQL)            │
                                                                               ▼
              Relay (one leader at a time) ──▶ ingest ──▶ Redpanda ──▶ materializer ──▶ Apply (dedupe: already applied, no-op)
```

- **Read-your-writes comes from the commit.** `Emit` returns after the state is committed; handlers call `Store.Applied`, which is
  true at once. The old "wait up to 3 s for the materializer" is gone.
- **Every hop is at-least-once, every consumer dedupes on the event id**, so effects happen once even across crashes.
- The materializer still consumes the log. For events the API already applied it finds them in `events_applied` and does nothing.

## A. Atomicity and Isolation

`store.WithTx` (`internal/store/tx.go`) is the only way to open a transaction. `TestNoTransactionIsOpenedOutsideWithTx` parses every
`.go` file under `backend/` and fails on any other `Begin`/`BeginTx`.

- Explicit isolation (a zero `TxOptions` is rejected); rollback on error **and on panic**; context deadline bounds the whole call.
- SQLSTATE `40001` (serialization failure) and `40P01` (deadlock) re-run the transaction, max 5 attempts, jittered backoff.
- `TxOptions.LockKey` queues same-key transactions behind a session advisory lock **before** the snapshot is taken (same
  connection). Money events are keyed by seller. Without it, 24 simultaneous top-ups for one seller exhausted their retries under
  SERIALIZABLE (found by `TestParallelTopupsEqualTheSerialSum`); with it they queue. Correctness never depends on it.

| Path | Isolation | Notes |
|---|---|---|
| Apply of `payment.*`, `wallet.*`, `invoice.*`, `sale.*`, `discount.*` | SERIALIZABLE + per-seller queue | money |
| Apply of every other event | READ COMMITTED | dedupe PK, constraints, and row locks (`swipe.*` locks the listing row first) |
| Invariant checker | SERIALIZABLE READ ONLY | one consistent snapshot |
| `SaveGapSnapshot` | READ COMMITTED | `ON CONFLICT DO NOTHING` |

A connection pool note: a hot seller's queued events each hold one pooled connection while they wait (the pool is 10). That is
head-of-line blocking for that seller only, and bounded by the pool; raise `MaxOpenConns` before scaling a single seller's traffic.

## B. Idempotency (exactly-once effects)

| Entry point | Idempotency key | Mechanism |
|---|---|---|
| Any event | event id | `events_applied` PK, `outbox.id` UNIQUE |
| Safaricom STK callback | `DeterministicID("payment.completed", payment, receipt)` (failed: result code) | same fact, same event id: a redelivery is a no-op |
| Safaricom C2B (till payment) | `DeterministicID("sale.recorded", trans_id)`; sale and invoice ids derive from the receipt | same; plus `UNIQUE(trans_id)` on sales |
| Kafka redelivery | event id | `events_applied` |
| HTTP write with `Idempotency-Key` | (caller, key) | `idempotency_keys` PK; replay returns the stored response; same key + different request = 422; a 5xx releases the key |
| Scheduler jobs | event id (jobs emit through the same Emitter) | unique indexes (`invoices_sale_uidx`, top-up `ref`) |

Races that used to be pre-check-then-write are closed by constraints or locks, not by checks: one shop per user
(`sellers_user_uidx`), one listing per photo (`listings_capture_uidx`), one open alert per cell, one hold per lead
(`wallet_locks` UNIQUE), one top-up credit per payment (`wallet_ledger_topup_uidx`), one right-swipe count per buyer
(listing row lock, new). An event the database refuses now fails **at emit** with `emit.ErrRejected`, and nothing, including its
outbox row, is written; the handlers for sign-up, shop creation and listing creation turn that into the same 409 they always returned.

## C. Consistency

Migration `0012_acid_constraints.sql` (every statement idempotent; checks are added `NOT VALID` then `VALIDATE`d, so existing bad
data fails the migration loudly): ledger shape per reason, hold settled-ness, whole-shilling payments, sale/invoice shape,
display price >= base price, the `captures.status` and `listings.status` sets that migrations 0004/0005 had dropped, plus
triggers (`soko_guard`) for the state machines: `wallet_ledger` is append-only; holds, payments, sales and invoices cannot be
un-settled, un-completed or un-signed and their identifying fields are immutable; listings and captures follow their transition tables.

**Why almost no foreign keys.** The log is keyed by subject id, so events about different entities (a seller, its payment, its
listing) sit on different partitions and are applied in no defined order, each in its own transaction. A foreign key would turn
"the payment arrived before the seller" from a short delay into a parked event and a lost credit; `DEFERRABLE INITIALLY DEFERRED` does
not help because the parent arrives in a different transaction. The one safe key is `invoices.sale_id -> sales.id` (written by one event in one transaction).
Cross-entity references are checked after the fact by the invariant checker instead.

**Invariant checker**: `sokotool invariants` (`make invariants`; run by the smoke job and nightly). 20 checks: ledger sums equal balances;
locked equals the sum of held leads; no negative balances; every completed top-up has exactly one ledger entry and no ledger credit lacks one;
completed activation verifies the shop; every settled hold has exactly one settlement entry; one invoice per sale and none missing;
invoice numbers have no gaps (transient while a lower number is released and a higher one is in flight: run when quiet);
state rows have their `events_applied` row; no published or sold listing without an attached capture; one listing per capture; one shop per user;
no negative stock; no dead-lettered or unapplied outbox events.

## D. Isolation proofs (`internal/acid`)

Parallel top-ups, duplicate Safaricom callbacks (16 concurrent redeliveries and 12 re-emissions), 20-way double spend of lead fees,
12 simultaneous holds on one lead, capture/release races, 16 simultaneous sign-ups for one phone, concurrent swipes, concurrent HTTP
requests with one `Idempotency-Key`. Each asserts the **serial result** and runs the invariant checker. Injected 40001/40P01 and a real
write-skew and a real deadlock are retried to the serial result (`internal/store/tx_test.go`).

## E. Durability

- **PostgreSQL** (`infra/postgres/postgresql.conf`, used by dev and production): `synchronous_commit=on`, `fsync=on`, `full_page_writes=on`,
  `archive_mode=on`, `archive_timeout=60`. `TestBackupDestroyRestore` takes a base backup of a real cluster, keeps writing, forces a
  WAL switch, crashes the server, **deletes the data directory**, restores base backup + archived WAL, and requires: every invariant holds and the data equals what had
  been committed and archived. The newest un-archived commit is lost, which is the RPO window.
  **Measured** (this sandbox, a few hundred rows): restore + WAL replay 370 ms; the un-archived tail written 694 ms before the crash was lost.
  **This is not a production RTO**: it scales with database size and WAL volume. Measure it on a production-sized copy. The RPO is bounded by
  `archive_timeout` (60 s) **only if the archive is off the machine**: dev archives to a local volume; production must ship WAL to
  other durable storage (WAL-G or pgBackRest to R2, or a streaming replica). That is not provisioned.
- **Redpanda**: the producer already uses `acks=all` (`internal/bus/kafka.go`). Production topics: replication factor 3 and
  `min.insync.replicas=2` (`KAFKA_REPLICATION=3 KAFKA_MIN_ISR=2` when creating topics on a 3-broker cluster; to fix existing topics:
  `rpk topic alter-config events events.dlq --set min.insync.replicas=2` and reassign partitions to RF 3). The compose stack is a single broker, RF 1: **DEV ONLY**.
  Because every event is also in the PostgreSQL outbox until published, a log outage delays events but does not lose them.
- **Redis**: AOF with `appendfsync everysec` on a volume. Loss semantics: a crash loses at most the last second of sessions, OTPs, rate-limit counters and nonces.
  Those are re-creatable (a user logs in again, a nonce window is short); money state is never in Redis.
- **Crash recovery** (real `kill -9` of a child process): the materializer between its last statement and COMMIT
  (`TestKillNineMaterializerBetweenDedupeAndCommit`: nothing half-applied, redelivery yields the clean-run state) and the relay between the log
  acknowledging a row and the row being marked sent (`TestKillNineRelayBetweenPublishAndMarkSent`: published twice, applied once).
- **Replay**: `TestReplayInCommitOrderRebuildsTheSameState` replays the whole log into an empty database and diffs every derived table: identical.
  Replay must be in commit (timestamp) order. Partition-interleaved replay is **not** deterministic by design, because a hold on a seller's partition can be consumed
  before the top-up on a payment's partition. Live state avoids this because it is decided at commit (`TestLateOutOfOrderMaterializerChangesNothing`).

## F. Migrations

`TestMigrationsApplyToAnEmptyDatabaseAndRerunIsANoOp`, `TestMigrationsApplyOverASeededDatabase` (seed on the pre-0012 schema with real reducers, migrate, nothing lost,
invariants hold, re-run is a no-op), `TestEveryShippedMigrationIsSafeOrReviewed` and the linter's own test. CI also refuses edits to applied migration files (`scripts/check_migrations.sh`).

## Behaviour changes this work made

1. `Emit` no longer POSTs to ingest from the request handler: it commits to PostgreSQL, and a relay publishes. The API, scheduler and verifier therefore need `DATABASE_URL` and each starts a relay (one leader publishes at a time).
2. An event the database refuses fails the command immediately instead of being parked silently after the response (sign-up, shop and listing races keep their 409s; other handlers answer 503 "try again").
3. Safaricom callback and till-payment event ids are deterministic.
4. `Idempotency-Key` is honoured on writes (optional header; absent = unchanged behaviour). The scope is the bearer token, so a retry after a token refresh is a new key.
5. Fixed: concurrent right-swipes by one buyer over-counted `right_swipes`; a top-up consumed before its seller existed was lost from the balance.
6. `.env` needs `POSTGRES_PASSWORD` (`make init` adds it; for an existing `.env` append a line). CockroachDB, `db-init` and port 8088 are gone.
7. Money events run SERIALIZABLE; some previously tolerated illegal updates are now refused by the database.
