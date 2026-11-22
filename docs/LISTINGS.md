# Listings (Week 5)

A listing is created from a **verified capture** (Weeks 3-4), edited, published, and eventually sold, expired or deleted. Every change is an event; `listings` is derived state.

## Lifecycle

```
                     ┌───────────── flagged ◄────────────── (capture needed review, or category contradicts the camera)
 capture ──create──► draft ──publish──► published ──sold──► sold      (kept forever as a sale record)
                       │                   │  ▲
                       │                   │  └── renew ──┐
                       │                   └──expires──► expired ─── renew (relist)
                       └──── delete (any state except sold) ──► deleted
```

| Action | Endpoint | Rules |
|---|---|---|
| Create | `POST /v1/listings` `{capture_id, base_price_cents, title?, description?, category?, subcategory?, condition?, publish?}` | capture must be yours, `verified` or `review`, unused, taken within **100 m** of your shop. The AI suggestion fills anything you leave out; your input wins. `review` captures and categories the camera contradicts create a **flagged** listing (never published). |
| Read | `GET /v1/listings/{id}` | owner: any state, **base price only**. Everyone else: only a live, unexpired listing, **display price only**. |
| Edit | `PATCH /v1/listings/{id}` | draft/published/flagged. Price edits recompute the buyer price. Changing category re-applies that category's markup and re-checks it against the camera's detections. |
| Publish | `POST /v1/listings/{id}/publish` | drafts only. Creates the stripped public image. Needs an activated shop where `REQUIRE_VERIFIED_SELLER` is on. |
| Sold | `POST /v1/listings/{id}/sold` | live listings only |
| Renew | `POST /v1/listings/{id}/renew` | live (extends) or expired (relists) for another term |
| Delete | `DELETE /v1/listings/{id}` | not for sold listings |
| My listings | `GET /v1/sellers/me/listings?status=live\|draft\|sold\|expired\|flagged&limit=&cursor=` | newest first, keyset pagination, deleted hidden |
| Image | `GET /v1/listings/{id}/image` | public, live listings only |

Errors: `invalid_state` 409 (wrong state for the action), `capture_used` 409, `not_ready` 409 (still being checked), `capture_unusable` 422, `location_too_far` 422, `seller_not_verified` 403.

## Money

Sellers enter and see only `base_price_cents` (what they pocket). Buyers see `price_cents` = base + markup, rounded half-up in integer cents. The markup is **5-20 %, default 10 %**, per category (`MARKUP_BY_CATEGORY=Electronics=8,Food=12.5`), recorded on each listing when it is created or its category changes. Seller responses never contain the buyer price or the markup; buyer responses never contain the base price (both are tested).

## Location

A listing's location is the capture's GPS, and it must be within 100 m of the shop's registered point; otherwise `location_too_far`. (Seller-initiated shop re-verification, spec 1.5, is not built yet.) Coordinates are stored as plain lat/lng; PostGIS arrives with the buyer deck in Week 6.

## Public images

The capture's original (EXIF with GPS, up to 8 MB) stays private. Publishing writes a separate **re-encoded copy, longest side 1024 px, with all metadata removed**, to `public/listings/{id}.jpg`. Only that copy is ever served. Tested: no EXIF, no GPS, bounded size.

## Expiry

Spec 1.8 describes dead-stock *suggestions* but no listing term, so this is a **business decision, easy to change**: published listings last `LISTING_TTL_DAYS` (default 30) and then expire; sellers renew with one call. The `scheduler` service emits `listing.expired` once a minute for due listings (several replicas are safe). Buyers stop seeing a listing the moment its time is up, even if the scheduler is late.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `MARKUP_BY_CATEGORY` | none (all 10 %) | `Category=percent,...`, each 5-20, categories from the taxonomy; startup fails on a typo |
| `LISTING_TTL_DAYS` | 30 | 1-365 |
| `REQUIRE_VERIFIED_SELLER` | `true` in production, `false` otherwise | only activated shops may publish. A shop is activated by paying the activation fee (`POST /v1/sellers/me/activate`, see [MPESA_INTEGRATION.md](MPESA_INTEGRATION.md)); without M-Pesa configured nobody can pay it, so production would block all publishing |

## Known gaps

- **Flagged is a dead end for now.** There is no moderator tool or "unflag" action, so a flagged listing can only be deleted (and its photo cannot be reused). Moderation is the missing piece; the status and reasons are recorded for it.
- Admin approval of review captures, seller notifications, and shop re-verification are not built.
- No buyer discovery yet (deck, search): `GET /v1/listings/{id}` only fetches one known listing. That is Weeks 6-7.

## Stock and short code (Week 10)

Every listing has a `quantity` (default 1) and an optional `short_code`, set with `PUT /v1/listings/{id}/stock`. A customer paying the shop's till types the short code as the M-Pesa account number; each matched payment takes one from stock, and the last one marks the listing `sold`. See [ETIMS_INTEGRATION.md](ETIMS_INTEGRATION.md).
