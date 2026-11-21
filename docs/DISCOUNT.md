# The member discount gate and consent (Week 8)

Spec 3.3 (the 10% member discount hook), 1.6 (dual price) and 6.1 / C5 (consent-native data).

## What the buyer sees

Every buyer-facing listing (deck card, search result, similar / also-viewed, detail page, saved list) carries a `discount` block:

```json
{"percent": 10, "unlocked": false}
{"percent": 10, "unlocked": true, "member_price_cents": 3500000, "saved_cents": 350000}
```

`price_cents` is always the display price. A locked listing reveals nothing of the base price: no member price, no amount saved (the store query returns zeros unless the listing is unlocked, so a locked row cannot leak it). Sellers never see any of this; they see only their own base price.

## Unlocking: `POST /v1/discount/unlock`

`{listing_id, email, age_bracket, gender?, consumer_needs?, consent}`

- **First time** (not yet a member): `email` (validated, lower-cased), `age_bracket` (`18-24`, `25-34`, `35-44`, `45-54`, `55+`) and `consent: true` are required. `gender` (`male`, `female`, `prefer_not_to_say`) and `consumer_needs` (any of Electronics, Fashion, Home, Food, Agriculture, Services, Vehicles, Other) are optional. One `discount.unlocked` event carries the profile, the consent and the listing; the materializer applies them in one transaction, consent first.
- **Once a member**: `{listing_id}` alone unlocks any other listing ("subsequent taps skip the modal"). Sending a full form again replaces the profile.
- **Already unlocked**: answers `200` with the same data and emits nothing.
- Own listings, drafts and unknown listings cannot be unlocked (400 / 404). 30 a minute per buyer.
- The response is `{"discount": {listing_id, unlocked, percent, price_cents, member_price_cents, saved_cents}}`; the buyer sees "You saved KES X (10%)" from it.

`discount_unlock` consent **cannot be granted any other way** (`POST /v1/users/me/consent` rejects it): granting it without the form would make a "member" who left no email or age bracket. It can always be withdrawn there.

## Where consent is enforced

Not only in the handler. Every write and read of what the gate collects carries the consent check, so order, replays and bugs cannot get around it:

| Where | Rule |
|---|---|
| Profile write (`email`, `age_bracket`, `gender`, `consumer_needs`) | the `UPDATE` applies only while a `consents` row for `discount_unlock` is granted |
| Unlock write (`discount_unlocks`) | the `INSERT` applies only while consent is granted and the user is not deleted |
| Out-of-order consent | a consent decision older than the stored one never overwrites it, so a late grant cannot undo a newer withdrawal |
| Reading the member price | `Store.Discounts` joins the consent: the moment it is withdrawn every listing reads as locked, whatever a cache or an earlier response said. The deck body is cached for 60 s, so discounts are never part of the cached body: they are attached fresh to every response |
| Withdrawing (`consent.revoked` for `discount_unlock`) | erases `email`, `age_bracket`, `gender` and `consumer_needs`, and deletes every unlock. Guarded so a late revoke cannot erase data granted after it. The `consent_log` keeps both decisions |
| Deleting the account | erases the same data and the unlocks |

`consent_log` rows carry the platform's **ed25519 signature over the event** that recorded the decision, and the privacy-policy version (`2026-10`): evidence of who agreed to what, when. This applies to every consent event, including terms and marketing at signup (rows written before Week 8 have an empty signature).

Only a `discount_unlock` or `analytics` consent gates anything today: the first gates the data above, the second the search-location cell. `marketing` is recorded; nothing sends marketing yet.

## Where this differs from the spec text, and why

| Spec | Built | Why |
|---|---|---|
| "Discount amount stored in `buyer_intents.meta`" | `discount_unlocks (user_id, listing_id, event_id, at)`; the amount is derived from the listing | buyer intents do not exist yet; the table holds no price so a later price edit cannot leave a stale amount |
| "Save 10% — KES X" | `percent` is the listing's configured markup (10), `saved_cents` is exact | **the label is not arithmetic**: a 10% markup on KES 35,000 displays KES 38,500, and unlocking saves KES 3,500, which is 9.1% of 38,500. Decide whether the tag should say 9% (the true share of the display price) before launch |
| "signature" on the consent entry | the platform's event signature | there is no user-device key; the signature proves the platform recorded the decision, unaltered |
| Gate data "stored in users" | same, and erased on withdrawal | consent that cannot be withdrawn is not consent |

## Known gaps

- **The email is in the signed event.** The event log is append-only, like the phone number in `user.created`. Account deletion erases the derived tables, not the log. Erasing PII from an immutable log (encrypting it per user and discarding the key, or keeping it out of the log) is not designed yet and should be before launch.
- **Events do not carry `consent_context`** (the envelope field exists, nothing fills it). The spec's "consent auditor" (verifies every event has valid consent) is a future event-log consumer and needs it.
- Revoking also clears `consumer_needs` even if the buyer set them through `PATCH /v1/users/me`, the conservative reading of "withdraw".
- Nothing yet uses the collected data (segmentation, corporate products); the consent checks are in place for when something does.
