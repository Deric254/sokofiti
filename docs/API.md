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

## Health

`GET /healthz` (liveness) · `GET /readyz` (database + Redis).
