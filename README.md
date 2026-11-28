# SokoFiti

A DericBi product — a camera-verified local marketplace that turns every action into a signed, consented, geolocated demand signal.

**Phase 1 · Weeks 1–11 of 16 (this repo):** the event log, its front door, the materializer that derives state from it, the public API for phone-OTP authentication, users, consent and sellers, the live-camera capture gate (nonce, EXIF/GPS/hash verification, device attestation, image storage) with its Flutter client module, the verification pipeline (screen-recapture forensics, object consistency, and LLM enrichment through a multi-provider failover chain, free providers first, paid as fallback), listings (create from a verified photo, edit, publish, sell, renew, expire, delete; seller/buyer price views; stripped public images), and the buyer deck (PostGIS radius query, the 4-organic + 6-global allocation algorithm with seller/boost caps and new-listing injection, swipes, impression counting and a full audit trail), and search (natural-language finder: LLM query parsing, BGE embeddings with pgvector, text fallback, similar items, "also viewed"), and the member-discount gate with consent enforced in the database (email, age bracket and needs captured only with consent, erased on withdrawal), and the seller wallet with M-Pesa STK Push top-ups, the KES 100 shop activation, an append-only ledger and lead-fee holds, and till payments (M-Pesa C2B) matched to listings with inventory and an eTIMS invoice outbox, and the supply-demand gap engine with its alerts, the deficit tracker and a ClickHouse analytics writer. Everything else in the v6.0 spec builds on this.

```
 mobile/web ─▶ api (Go) ──signs & POSTs──┐        reads derived state ◀── CockroachDB
               auth · users · sellers     ▼        sessions/OTP/limits ◀─ Redis
 signed event ─▶ ingest (Go) ─▶ Redpanda "events" ─▶ materializer (Go) ─▶ CockroachDB
   ed25519        validate +        keyed by           idempotent, replay-safe     users · sellers · listings
                  verify · 202      subject.id         bad payloads → events.dlq   + internal read API
```

## Run it in 10 minutes

Prerequisites: Docker 24+ with Compose v2, Go 1.22+, `openssl`, `uuidgen`.

```bash
make init      # generates ed25519 signing keys + API token into .env (once)
make up        # builds and starts everything; waits until all services are healthy
make demo      # posts a signed user.created event, then reads the derived user back
make test-models # model-runner + Go<->ONNX live tests (pip install -r tools/modelrunner/requirements-dev.txt)
make signup    # signs up through the public API; the OTP appears in `docker compose logs api`
```

Or by hand:

```bash
set -a; . ./.env; set +a
ID=$(uuidgen | tr A-Z a-z)
EV=$(cd backend && go run ./cmd/sokotool sign user.created "$ID" '{"phone":"+254791360805","display_name":"Deric"}')
curl -XPOST localhost:8080/v1/events -H 'Content-Type: application/json' -d "$EV"      # 202 {"id":"…"}
curl localhost:8081/v1/state/users/$ID -H "Authorization: Bearer $INTERNAL_API_TOKEN"   # derived row
```

| Service | URL | Purpose |
|---|---|---|
| **api** | `localhost:8082` | public API — see [docs/API.md](docs/API.md) |
| capture images | volume `blobs` (`BLOB_DIR=/blobs`) | development store, no extra service; production uses Cloudflare R2 through `S3_ENDPOINT` |
| scheduler (health) · verifier (health) · model runner | `8084` · `8083` · `8090` | Weeks 4-5 services; the scheduler also embeds listings (Week 7) and runs the wallet jobs (Week 9), the eTIMS invoicing job (Week 10) and the gap engine (Week 11) |
| analytics (health) | `8085` | Week 11, optional (`make up-all`): copies events into ClickHouse, without personal data |
| ingest | `localhost:8080` | `POST /v1/events`, `/healthz`, `/readyz` |
| materializer | `localhost:8081` | `GET /v1/state/{users,sellers,listings}/{id}` (bearer token), health |
| CockroachDB UI | `localhost:8088` | inspect derived state |
| Redpanda | `localhost:19092` | Kafka API for host tools |
| Redis | 6379 | sessions, OTP, limits |
| ClickHouse (profile `analytics`) · Meilisearch (profile `later`) | 8123 · 7700 | optional; ClickHouse is written by `analytics`, nothing uses Meilisearch yet |

All ports bind to `127.0.0.1`. CockroachDB runs `--insecure`: **local development only**.

## Test

```bash
make test      # unit tests, vet, gofmt check, -race
TEST_DATABASE_URL='postgres://user:pw@localhost:5432/db?sslmode=disable' \
TEST_REDIS_URL='redis://localhost:6379/0' make test      # + integration tests
```

Plain PostgreSQL needs three extensions in the test database: `CREATE EXTENSION postgis; CREATE EXTENSION vector; CREATE EXTENSION pg_trgm;` (on Ubuntu: `postgresql-16-postgis-3`, `postgresql-16-pgvector`). CockroachDB has all of them built in. CI installs them in the `backend` job.

Integration tests run the real pipeline in-process (API → signed event → ingest → log → materializer → SQL) against live PostgreSQL and Redis. **The store tests `DROP` the state tables — use a throwaway database and Redis.** Packages run one at a time (`-p 1`) because they share that database.

## How it works

**Event envelope** — see `backend/internal/event`. Fields: `id`, `type`, `key_id`, `actor`, `subject`, `geo?`, `payload`, `proof?`, `timestamp`, `signature`. `key_id` (not in the original spec) selects the producer's public key so keys can rotate.

**Signing** — the signature is ed25519 over the *canonical form* of the event: JSON without `signature`, object keys sorted, no insignificant whitespace, numbers kept verbatim. Any language can implement this; key order and whitespace on the wire don't matter.

**Ingest guarantees** — strict JSON (unknown fields rejected), ≤ 64 KB body, ≤ 32 KB payload, known type and role, lowercase UUIDs, timestamp not > 5 min in the future, valid signature from a known key. `202` is returned only after the broker acknowledged with all in-sync replicas. Events are keyed by `subject.id`, so all events about one entity are ordered.

**Materializer guarantees** — at-least-once delivery, exactly-once effect: the dedupe row (`events_applied`) and the state change commit in one transaction. Transient failures retry with backoff and block the partition (correct ordering over throughput). Payloads that can never apply go to `events.dlq` with the error in a header and do not block the stream. Offsets commit only after success. Illegal listing transitions (e.g. `sold` from `draft`) are ignored. `user.deleted` anonymises PII and later updates cannot resurrect it.

**Money** — integer cents only. `display_price = base + base × markup%`, rounded half-up (`35,000 → 38,500` at 10%).

**State tables have no foreign keys** by design: partitions are per-subject, so cross-entity ordering is eventual. The whole schema can be rebuilt by replaying the log.

## Authentication and security model (Week 2)

- **Passwordless:** phone + 6-digit OTP. Codes are stored only as keyed hashes (HMAC-SHA256 with `OTP_PEPPER`), single-use, attempt-limited; concurrent use of one code succeeds exactly once (tested).
- **Tokens:** short-lived HS256 access JWT (only one header form is accepted, so `alg=none` and algorithm confusion fail) bound to a Redis session; logout, deletion or refresh-token theft kills the session and every access token with it, immediately.
- **Rotating refresh tokens** stored as SHA-256 hashes, with reuse detection.
- **Writes are events, reads are state:** the API never writes derived tables. Mutating calls wait up to 3 s for the materializer so clients get read-your-writes; signup issues no tokens until the account is confirmed to exist.
- **Abuse limits:** per-IP limits on auth endpoints (fail closed), per-user limit on the rest, per-number OTP limits, strict body size/shape checks, one shop per user.
- **Privacy:** `user.deleted` anonymises the row, clears consents, suspends the shop and ends all sessions; the consent audit log keeps user ids only. No phone numbers or codes are written to request logs.
- **Production guard:** the API refuses to start in `APP_ENV=production` with the dev SMS sender (it prints codes). Production uses `SMS_PROVIDER=africastalking` with `AT_USERNAME`, `AT_API_KEY`, optional `AT_SENDER_ID`.

## Live-camera capture (Week 3)

A seller can only add a photo by taking it live, in the real app, on a real device. The server enforces it; the client merely cooperates. Full protocol: [docs/CAPTURE_PROTOCOL.md](docs/CAPTURE_PROTOCOL.md).

- **Single-use nonce** (Redis, 5 min TTL, bound to the user, burned on first use or on any failed attempt) must be obtained before the camera opens.
- **The server reads the photo itself**: SHA-256 must match `sensor_hash`; the JPEG must decode (with a decompression-bomb guard); its own EXIF timestamp must agree with the claimed time and be < 5 min old; its own EXIF GPS (if present) must agree with the claimed position; accuracy must be ≤ 100 m. Gallery photos, screenshots (no EXIF) and forged claims fail.
- **Unique photos:** one SHA-256 can back only one capture platform-wide.
- **Device attestation** bound to *this nonce and this image* (Google Play Integrity; requires an unmodified Play-recognised app on a device meeting full device integrity). The development verifier is refused in production.
- **Storage:** original image in storage (a local directory in development, Cloudflare R2 in production); the append-only event `capture.accepted` records the proof chain without the raw attestation token.
- **Client:** `mobile/packages/sokofiti_capture` (camera plugin directly, no gallery dependency; CI fails if one appears).

## Verification and LLM enrichment (Week 4)

Every accepted capture is judged by the `verifier` service: screen-recapture forensics → (hard reject, before any paid call) → object detection → LLM enrichment → consistency → verdict `verified` / `review` / `rejected`. Details and thresholds: [docs/VERIFICATION.md](docs/VERIFICATION.md).

- **Any LLM, free first:** `LLM_PROVIDERS=gemini,groq,openrouter,deepseek,anthropic` builds an ordered failover chain over OpenAI-compatible providers (Gemini, Groq, OpenRouter, Mistral, Cloudflare, DeepSeek, OpenAI, Together, local Ollama, or any custom one) plus native Anthropic. Per-provider daily caps, rate-limit cool-downs, circuit breaker, and a retry-for-an-hour fallback. **Free tiers are disabled by default in production** (they may train on submitted photos); EXIF/GPS is stripped before any image leaves the platform. See [docs/LLM_PROVIDERS.md](docs/LLM_PROVIDERS.md).
- **Models are optional until you have them:** the heavy models run in a small generic ONNX service (`tools/modelrunner`, weights in `models/`); without weights the object check is skipped and a built-in spectral heuristic provides review-only screen detection. **No trained weights ship with this repo**: the screen classifier needs your labelled data and the detector should be fine-tuned on local goods (`models/README.md`).
- **Honest limits:** the heuristic is calibrated on synthetic images only and can never reject on its own; `review` is a status, not yet a moderation workflow.

## Listings (Week 5)

A seller turns a verified photo into a listing with one call (the AI suggestion pre-fills title, description, category and condition; the seller sets the price). Rules enforced and tested: the photo must be within **100 m of the shop**; a photo that needed review, or a category the camera contradicts, makes a **flagged** (unpublishable) listing; sellers see only the **base price**, buyers only the **display price** (base + 5-20 % markup, per category); the public photo is a **re-encoded copy with no EXIF/GPS**; one photo backs exactly one listing, even under a race; listings **expire after 30 days** (a `scheduler` service) and are renewable. See [docs/LISTINGS.md](docs/LISTINGS.md).

## Buyer deck (Week 6)

`GET /v1/deck` deals 10 cards near the buyer: positions 1/4/7/10 organic (proximity-weighted sample), the other six the best-scoring listings in range, at most 2 per seller, boosted cards capped at 30 % and never able to outweigh proximity and recency, up to 2 brand-new listings placed ahead of sponsored ones. Buyer position is never stored; every deck is audited slot by slot; impressions and swipes are exactly-once events. At 20,000 live listings a deck takes roughly 20-270 ms to build (depending on radius and how loaded the machine is) and about 1 ms when cached; these are noisy development-sandbox figures, see [docs/DECK.md](docs/DECK.md). **Requires PostGIS on PostgreSQL.**

## Search (Week 7)

`POST /v1/search` takes a request in plain words, parses it into attributes (LLM), embeds it (BGE-small-en, 384-d), and ranks nearby listings by similarity x proximity x recency, with a trigram text fallback when embeddings are unavailable. Every dependency is optional and skipped, never fatal, when down. Listing vectors are derived data kept current by the scheduler. Needs PostgreSQL with `postgis`, `vector` and `pg_trgm`. Rules, configuration, spec deviations and measured latency: [docs/SEARCH.md](docs/SEARCH.md).

## Member discount and consent (Week 8)

Every buyer-facing listing shows a locked discount; `POST /v1/discount/unlock` takes the buyer's email, age bracket, needs and explicit consent, records the consent with the platform's signature, and reveals the member (base) price. Withdrawing consent erases the data and relocks everything on the next request, even from a cached deck. Rules, enforcement points, spec deviations and **one thing to decide before launch (the "10% off" label is 9.1% of the displayed price)**: [docs/DISCOUNT.md](docs/DISCOUNT.md).

## Wallet and M-Pesa (Week 9)

Sellers top up a wallet and pay the KES 100 activation fee through M-Pesa Express (STK Push). The platform sends the prompt, Safaricom reports the result to a secret callback URL, and a completed payment credits the append-only ledger (or verifies the shop) in one transaction. Lead-fee holds (lock, capture, release) can never overdraw it, one lead never holds twice, and unclaimed holds return after 24 h. A scheduler job reconciles lost callbacks and checks hourly that balances equal the ledger. Rules and setup: [docs/WALLET.md](docs/WALLET.md), [docs/MPESA_INTEGRATION.md](docs/MPESA_INTEGRATION.md). **No live Daraja call has been made; run a sandbox top-up before relying on it.**

## Till payments, stock and eTIMS invoices (Week 10)

A customer pays a shop's till typing a listing's short code; Safaricom reports it; the payment is matched to the shop and listing, takes one from stock and queues an invoice in one transaction. A job sends each invoice to an eTIMS integrator in order, recording every attempt first, so an invoice is never signed twice and signed numbers have no gaps. Payments that cannot be matched are kept for the shop to assign by hand. Flow, failure handling and what you must arrange (an integrator, KRA PINs, C2B URL registration): [docs/ETIMS_INTEGRATION.md](docs/ETIMS_INTEGRATION.md). **No real integrator or Daraja C2B call has been made, and the integrator's API shapes are a generic assumption to be adapted.**

## Gap engine, deficit tracker and analytics (Week 11)

Every 15 minutes the scheduler measures, per area, category and price bracket, how much buyers want (searches with a consented location, plus right swipes) against how much is on sale, records the snapshot for trends, and raises an alert when the gap index passes 0.7 with real demand. The deficit tracker lists what buyers searched for and found nothing, only if at least three different buyers did, with a CSV export safe to open in a spreadsheet. A separate `analytics` service copies events into ClickHouse with an allowlist that keeps personal data out. Owner endpoints are under `/v1/insights` (internal token). Rules and caveats: [docs/GAP_ENGINE.md](docs/GAP_ENGINE.md), [docs/ANALYTICS.md](docs/ANALYTICS.md). **The ClickHouse writer has never run against a real ClickHouse; the thresholds are untuned.**

## Layout

```
backend/   Go services: cmd/{ingest,materializer,sokotool}, internal/*, migrations/
mobile/    Flutter: packages/sokofiti_capture (Week 3); apps follow        web/   Next.js dashboards + SEO (Week 12+)
infra/     Pulumi (Week 16)              docs/  API docs and runbooks
```

## Verified vs. not yet verified

**Verified in development (Go backend):** all tests pass under `-race` (26 packages), against PostgreSQL 16 and Redis 7, 84.4% statement coverage (86-100% on the rule-heavy packages: `listing`, `enrich`, `deck`, `vision`, `imaging`, `llm`, `verify`, `capture`, `attest`, `auth`, `store`; the Kafka adapter in `bus` and the timer loops are not covered). **Mutation testing:** across Weeks 3-6 about 110 deliberate breakages of security, pricing, lifecycle, geo and allocation rules were each run against the suite. Every one is now caught; about a dozen initially survived, and each survivor exposed either a missing test (served-set expiry, out-of-order swipes, the new-listing boundary, page limits) or redundant code, which was fixed. Method notes that matter: the runs refuse to start without a passing baseline, ignore failures caused by infrastructure (the sandbox's database dies periodically), run one at a time under a lock, and verify the source tree is byte-identical afterwards. Other highlights: the S3 signer reproduces AWS's published SigV4 vector; attestation vectors were computed independently in Python; the Go client, the Python model runner and **real ONNX Runtime agree to 5 decimal places** (`make test-models`); the full path API -> signed event -> log -> materializer + verifier -> database -> API runs in-process, including provider outages, an hour of retries, redelivery, a corrupt-image capture, racing requests, and a 20,000-listing deck. Measuring at that scale found real defects that functional tests had not (a nil-slice bug that made a query silently return nothing, and an exact-distance sort that cost 720 ms). The `api` and `verifier` binaries refuse unsafe configuration.

**Not yet exercised: please run these and report anything that fails:**
- **CockroachDB.** Week 6 added spatial columns and GIST indexes; the SQL is written to be portable but was only ever run on PostgreSQL + PostGIS.
- **Real LLM providers.** Every adapter is tested against fake servers that check the exact wire format each API documents, never against the live services. Provider default model names and free-tier terms are from memory and may be out of date (override them; see docs/LLM_PROVIDERS.md).
- **ClickHouse** (Week 11: the writer is tested against a fake HTTP server only). **An eTIMS integrator** (Week 10, none chosen: the client is a generic OSCU-style adapter) and **Safaricom Daraja** (Weeks 9-10) and the **Hugging Face / Cloudflare embedding APIs** (Week 7): tested only against fakes of their documented shapes, never live. Run a sandbox top-up end to end first ([docs/MPESA_INTEGRATION.md](docs/MPESA_INTEGRATION.md)).
- **Trained models.** Nothing here has seen a real photo of a screen or a real market stall. The moiré heuristic's thresholds come from synthetic data; measure its false-positive rate on real captures before trusting it.
- **Flutter package and Kotlin snippet:** never compiled (no Flutter SDK here). Hand-reviewed; expect small fixes. A real phone is the decisive test.
- **Play Integrity against Google, EXIF on real phones** (the ±10 s EXIF/claim tolerance may need tuning).
- **`docker compose`** (images, health checks, `rpk`/`mc` flags written from documentation, never run), the Redpanda adapter on a live broker, SQL on CockroachDB itself, the Africa's Talking sender against the live API.

## Known gaps (deliberate, tracked for later weeks)

- Capture: the stripped public image rendition and the 100 m shop-location rule arrive with listings in Week 5; Android only (iOS App Attest later); original images (with GPS tags) are private proof artifacts and must never be served publicly.
- A genuinely attested device photographing a screen is caught only as well as the screen detectors are; the trained classifier does not exist yet (see above).
- Consent for the discount gate and the search-location log is enforced where the data is written and read; `marketing` is recorded but nothing uses it, events do not yet carry `consent_context`, and the buyer's email sits in the immutable event log (see [docs/DISCOUNT.md](docs/DISCOUNT.md) known gaps). Search query text itself is logged for every buyer (the position cell only with analytics consent).
- No CORS: native apps do not need it; it will be added, allow-listed, with the web dashboards.
- No email/password for sellers (spec S1 mentions it). Sellers stay `pending` until they pay the activation fee (needs M-Pesa configured).
- The API pre-checks then emits, so two simultaneous requests could both pass; the unique indexes and a 10 s per-key throttle make the loser fail safely, never corrupt data.
- Ingest has no rate limiting; it is internal-only and must sit behind the API gateway, never on the public internet.
- Single static `INTERNAL_API_TOKEN` on the read API; replace with service identity (mTLS/JWT) before multi-service rollout.
- `events_applied` grows forever; add retention once replay windows are defined.
- Observability is structured JSON logs + health checks; OpenTelemetry tracing and metrics are next.
