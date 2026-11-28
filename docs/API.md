# Public API — Week 2

Base URL (local): `http://localhost:8082`. JSON in, JSON out. Every response carries `X-Request-Id` and `Cache-Control: no-store`.

Errors share one shape: `{"error":{"code":"…","message":"…"}}`. Codes: `bad_request` 400 · `unauthorized` 401 · `invalid_code` 401 · `forbidden` 403 · `not_found` 404 · `conflict` 409 · `too_large` 413 · `unsupported_media_type` 415 · `rate_limited` 429 (with `Retry-After`) · `unavailable` 503 (safe to retry) · `internal` 500.

Request bodies are strict: unknown fields, trailing data and bodies over 32 KB are rejected. Authenticated calls send `Authorization: Bearer <access_token>`.

## Authentication

Phone numbers are accepted as `+254791360805`, `254791360805`, `0791360805` or `791360805` and normalised. Other countries need full international form.

| Method & path | Body | Success |
|---|---|---|
| `POST /v1/auth/otp` | `{phone}` | `202 {expires_in:300, resend_after:30}` — identical for known and unknown numbers |
| `POST /v1/auth/signup` | `{phone, code, display_name, accept_terms:true, marketing_consent?}` | `201 {user, tokens}` |
| `POST /v1/auth/login` | `{phone, code}` | `200 {user, tokens}` |
| `POST /v1/auth/refresh` | `{refresh_token}` | `200 tokens` (the old refresh token stops working) |
| `POST /v1/auth/logout` 🔒 | — | `204` |
| `GET /v1/auth/me` 🔒 | — | `200 {user, seller\|null}` |

`tokens` = `{access_token, refresh_token, token_type:"Bearer", expires_in}`. Access tokens last 15 minutes (`ACCESS_TTL`); refresh tokens 30 days, rotating.

**Codes:** 6 digits, valid 5 minutes, 5 wrong guesses burn the code, single use, 30 s resend cooldown, max 5 per number and 20 per IP per 15 minutes.
**Refresh reuse:** presenting an already-used refresh token is treated as theft and ends the whole session, including the newest tokens. Clients must always store the latest refresh token.
**Signup** also records acceptance of the terms (and marketing consent if given) as consent events.

## Users 🔒

| Method & path | Body | Success |
|---|---|---|
| `GET /v1/users/me` | — | `{user, consents}` |
| `PATCH /v1/users/me` | `{display_name?, consumer_needs?: string[≤20]}` | `{user}` |
| `DELETE /v1/users/me` | — | `204` — anonymises the account, suspends any shop, ends all sessions |
| `POST /v1/users/me/consent` | `{purpose: marketing\|analytics\|discount_unlock, granted: bool}` | `{consents}` |

Writes wait up to 3 s to see their own effect and return the updated resource. If the system is briefly behind they return `202 {"status":"pending"}`; re-`GET` shortly.

## Sellers 🔒

| Method & path | Body | Success |
|---|---|---|
| `POST /v1/sellers/register` | `{shop_name, lat, lng, radius_m?: 500\|1000\|2000\|5000}` | `201 {seller}` — one shop per user, status starts `pending` |
| `GET /v1/sellers/me` | — | `{seller}` or `404` |
| `PATCH /v1/sellers/me` | `{shop_name?, radius_m?}` | `{seller}` — shop location is not editable; suspended shops get `403` |

## Live-camera capture 🔒 (sellers)

The full device protocol, error table and client rules are in [CAPTURE_PROTOCOL.md](CAPTURE_PROTOCOL.md).

| Method & path | Body | Success |
|---|---|---|
| `POST /v1/capture/nonce` | — | `200 {nonce, expires_at}` — valid 5 minutes, single use, bound to you |
| `POST /v1/listings/upload` | multipart: `image`, `nonce`, `attestation_token`, `sensor_hash`, `exif_timestamp`, `lat`, `lng`, `accuracy_m` | `201 {capture}` |

Both require a registered, non-suspended shop. Limits: 30 nonces and 20 uploads per user per 10 minutes; image ≤ 8 MB.

## Listings 🔒

Full rules, lifecycle and money model: [LISTINGS.md](LISTINGS.md).

| Method & path | Notes |
|---|---|
| `POST /v1/listings` | `{capture_id, base_price_cents, ...optional overrides, publish?}` → `201 {listing}` |
| `GET /v1/listings/{id}` | seller view (base price) for the owner; buyer view (display price) for a live listing |
| `PATCH /v1/listings/{id}` | title, description, category+subcategory, condition, base_price_cents |
| `DELETE /v1/listings/{id}` | `204` |
| `POST /v1/listings/{id}/publish` · `/sold` · `/renew` | state transitions |
| `GET /v1/sellers/me/listings` | `?status=live\|draft\|sold\|expired\|flagged&limit=1-50&cursor=` → `{listings, next_cursor}` |
| `GET /v1/listings/{id}/image` | public (no login), live listings only |

## Buyer deck 🔒

Full rules, privacy and performance: [DECK.md](DECK.md).

| Method & path | Notes |
|---|---|
| `GET /v1/deck?lat=&lng=&radius=&cursor=` | `radius` 500/1000/2000/5000/10000 (default: the buyer's saved `radius_m`) -> `{deck_id, cards[], next_cursor}`; `X-Cache: hit` when served from the 60 s cache |
| `POST /v1/swipe` | `{listing_id, action: right\|left\|up\|down, deck_id?}` -> `202` |
| `GET /v1/me/interested` | live listings swiped right, newest first |
| `PATCH /v1/users/me` | now also accepts `radius_m` |

## Insights (platform owner) 🔑

Header `X-Internal-Token: <INTERNAL_API_TOKEN>`; 404 without it. Method, formula and privacy rules: [GAP_ENGINE.md](GAP_ENGINE.md).

| Method & path | Notes |
|---|---|
| `GET /v1/insights/gaps` | `?area=&category=&price_bracket=&min_gap_index=&min_demand=&limit=` -> `{computed_at, gaps[{area, center, category, price_bracket, searches, swipes, intents, supply, demand, gap, gap_index, trend, recommendation}]}` |
| `GET /v1/insights/gaps/history` | `?area=&category=` (required) `&price_bracket=any&days=7` -> `{points[]}` |
| `GET /v1/insights/alerts` | `?status=open\|resolved&limit=` -> `{alerts[]}` |
| `GET /v1/insights/deficit` | `?days=7&area=&min_users=3&limit=100&format=json\|csv`: searches with no results, only those at least 3 different buyers made |

## Sales, stock and invoices 🔒

Flow, rules and the invoice state machine: [ETIMS_INTEGRATION.md](ETIMS_INTEGRATION.md).

| Method & path | Notes |
|---|---|
| `PATCH /v1/sellers/me` | now also `till_number` (5-7 digits) and `kra_pin` (`P051234567K`); `""` clears; 409 if the till is another shop's |
| `PUT /v1/listings/{id}/stock` | `{quantity?: 0-100000, short_code?: 1-12 of [A-Za-z0-9-]}`; the listing view shows `quantity` and `short_code` |
| `GET /v1/sales` | `?status=completed\|unmatched&limit&cursor` -> `{sales[{id, listing_id?, trans_id, amount_cents, bill_ref, payer_name, msisdn, status, oversold?, paid_at, invoice?}], next_cursor?}` |
| `POST /v1/sales/{id}/assign` | `{listing_id}` -> `{sale}`; 409 if already matched, 404 for another shop's sale or listing |
| `GET /v1/invoices` | `?status=pending\|sending\|generated\|failed\|uncertain&limit&cursor` -> `{invoices[]}` |
| `GET /v1/invoices/{id}` | `{invoice: {id, sale_id, status, trader_invoice_no?, invoice_no?, receipt_signature?, qr_url?, attempts, last_error?, created_at, signed_at?}}` |
| `POST /v1/invoices/{id}/retry` | failed only (409 otherwise) |
| `POST /v1/payments/mpesa/c2b/{secret}/confirmation`, `/validation` | Safaricom's till-payment notifications. Not for clients; 404 without the secret |

## Wallet and payments 🔒

Money model, rules and the internal hold operations: [WALLET.md](WALLET.md). M-Pesa flow, callback security and setup: [MPESA_INTEGRATION.md](MPESA_INTEGRATION.md). All need a registered shop (404 otherwise) unless noted.

| Method & path | Notes |
|---|---|
| `GET /v1/wallet/balance` | `{available_cents, locked_cents}` |
| `GET /v1/wallet/ledger` | `?reason=topup\|lock\|capture\|release&limit=1-100&cursor=` -> `{entries[{id, reason, available_delta_cents, locked_delta_cents, ref?, at}], next_cursor?}`, newest first |
| `POST /v1/wallet/topup` | `{amount_cents (KES 10-150,000, whole shillings), phone?}` -> 202 `{payment_id, status: "pending", message}`. 409 `payment_in_progress`, 429, 503 `payments_unavailable` / `payments_busy`, 502 `payment_not_started` |
| `POST /v1/sellers/me/activate` | `{phone?}` -> 202 as above, for the activation fee; 409 already active, 403 suspended |
| `GET /v1/payments/{id}` | `{payment: {id, purpose, amount_cents, status, failure_reason?, created_at}}`; 404 unless it is yours |
| `POST /v1/payments/mpesa/callback/{secret}` | Safaricom's STK result. Not for clients; 404 without the secret |
| `POST /v1/wallet/lock`, `/capture`, `/release` | **internal**, header `X-Internal-Token`; 404 without it. Lock `{seller_id, ref?, amount_cents?}` -> 201 / 200 (same ref) `{lock, wallet}`, 402 `insufficient_funds`. Capture / release `{lock_id}` -> 200, 409 if already settled the other way |

## Discount 🔒

Full behaviour and where consent is enforced: [DISCOUNT.md](DISCOUNT.md). Every buyer-facing listing and card carries `discount: {percent, unlocked, member_price_cents?, saved_cents?}`.

| Method & path | Notes |
|---|---|
| `POST /v1/discount/unlock` | `{listing_id, email, age_bracket, gender?, consumer_needs?, consent}` -> `{discount: {listing_id, unlocked, percent, price_cents, member_price_cents, saved_cents}}`. First time needs email, age bracket and `consent: true`; afterwards `{listing_id}` alone. 400 invalid form / own listing, 404 not live, 429 over 30 a minute |
| `POST /v1/users/me/consent` | `discount_unlock` can only be withdrawn here (`granted: false`), which erases what the gate collected and relocks every listing |

## Search 🔒

Full behaviour, configuration and limits: [SEARCH.md](SEARCH.md).

| Method & path | Notes |
|---|---|
| `POST /v1/search` | `{query: 2-200 chars, lat, lng, radius?: 500\|1000\|2000\|5000\|10000}` -> `{search_id, source: vector\|fts\|none, results[] (deck card shape, up to 20), parsed?, suggestions? (only when there are no results)}`; 30 a minute per buyer |
| `GET /v1/search/suggestions?q=` | category names and queries at least 3 different buyers made; `{suggestions[]}`, empty for fewer than 2 characters |
| `GET /v1/search/history?limit=1-50` | the buyer's own recent distinct queries, newest first: `{history:[{query, at}]}` |
| `GET /v1/listings/{id}/similar` | live listings similar in meaning, within 2 km: `{listings[]}`; 404 unless the listing is live |
| `GET /v1/listings/{id}/also-viewed` | live listings at least 2 buyers also showed interest in, within 5 km: `{listings[]}` |

## Health

`GET /healthz` (liveness) · `GET /readyz` (database + Redis).
