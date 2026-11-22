# M-Pesa payments (Week 9)

Safaricom Daraja **M-Pesa Express (STK Push)**: the platform asks Safaricom to show the customer a payment prompt on their phone; the customer enters their PIN; Safaricom posts the result to a callback URL. Used for **wallet top-ups** and the **KES 100 shop activation fee**.

## Flow

```
seller app        API                           Safaricom Daraja               customer's phone
   | POST /v1/wallet/topup {amount_cents}                                           |
   |------------->| STK Push (amount, phone, callback URL)                          |
   |              |---------------------------->| prompt ---------------------------> |
   |              | emit payment.initiated (pending)                                 |
   |<-- 202 {payment_id, status: pending}       |                                    |
   |              |                             |<--------------- customer enters PIN |
   |              |<-- POST /v1/payments/mpesa/callback/{secret} (ResultCode, receipt, amount)
   |              | emit payment.completed  ->  materializer, ONE transaction:       |
   |              |    payment row completed + wallet ledger credit (or shop verified)
   | GET /v1/payments/{id} -> completed         |                                    |
```

- `POST /v1/wallet/topup {amount_cents, phone?}`: whole shillings, KES 10 to 150,000. Charges the account's phone unless `phone` is given (any Kenyan M-Pesa number).
- `POST /v1/sellers/me/activate {phone?}`: charges the activation fee (KES 100, `MPESA_ACTIVATION_FEE_KES`); on success the shop becomes `verified`, which is what `REQUIRE_VERIFIED_SELLER` checks. The fee is revenue: it does not touch the wallet. A suspended shop cannot pay its way back in.
- `GET /v1/payments/{id}`: the shop owner polls this while the customer is on the prompt: `{payment: {id, purpose, amount_cents, status: pending|completed|failed, failure_reason?, created_at}}`.

Nothing is credited until Safaricom confirms. The wallet is credited, or the shop activated, **in the same database transaction** that marks the payment completed, so "paid but not credited" cannot happen.

## Double charges

Daraja has no idempotency key, so the platform prevents a second prompt itself: a short Redis lock stops two simultaneous requests, and a payment still pending (up to 3 minutes, the life of a prompt) blocks another for the same purpose (409 `payment_in_progress`). A test fires eight simultaneous top-ups: exactly one prompt is sent. At most 6 payments are started per shop per 10 minutes.

## The callback

`POST /v1/payments/mpesa/callback/{secret}`. Safaricom callbacks carry no credentials, so:

1. The URL's last segment is a secret (`MPESA_CALLBACK_SECRET`, compared in constant time); anything else gets 404.
2. Even with the secret, nothing is believed that does not match a payment the platform started: the checkout id must belong to a pending payment and, on success, the **amount must equal** the amount asked for and the receipt number must be well formed.
3. A callback that cannot be attached (unknown checkout id, wrong amount, bad receipt) is **never dropped**: it is recorded in `unmatched_payments` and logged at error level, because money may have moved. The payment stays pending for a person to resolve.
4. A callback for an already-completed payment is acknowledged and ignored (Safaricom redelivers). The ledger additionally refuses a second credit for one payment.
5. Safaricom is always answered `{"ResultCode":0}` (unless the platform could not record the event, then 503 so it may retry), so it does not keep retrying.

Result codes: `0` success; `1032` cancelled by the customer, `1` insufficient funds, `2001` wrong PIN, other non-zero codes fail the payment with Safaricom's description. `1037` (the prompt timed out) is **not** treated as a verdict: the payment stays pending and reconciliation asks Safaricom.

A failure recorded in error is not final: a later success for the same payment (a callback, or reconciliation) completes it and credits the wallet.

## Reconciliation

A callback can be lost. Every hour the scheduler asks Safaricom (STK Push Query, at most one request per 1.1 s) about each payment pending for over an hour: a success completes it, a final failure fails it, "still being processed" or an unreachable Safaricom leaves it for the next pass. A payment Safaricom still cannot account for after **3 days** is marked failed (`unresolved after 3 days`). A payment recovered this way has no receipt number.

## Customers paying a till (C2B)

Separate from the STK Push flows above: here the customer starts the payment (Lipa na M-Pesa, Pay Bill or Buy Goods) to a **shop's till**, typing the listing's short code as the account number. Safaricom then reports it. What happens next (matching to the shop and listing, stock, unmatched payments, the invoice) is in [ETIMS_INTEGRATION.md](ETIMS_INTEGRATION.md).

- `POST /v1/payments/mpesa/c2b/{secret}/confirmation`: every completed payment. Same secret as the STK callback, compared in constant time; anything else gets 404.
- `POST /v1/payments/mpesa/c2b/{secret}/validation`: always answers accept (`{"ResultCode":"0"}`): money is never refused for a bookkeeping reason; what cannot be matched is kept as unmatched.
- The receipt number (`TransID`) and amount are validated (1 cent to KES 250,000); numbers and strings are both accepted for amount and shortcode, as Daraja sends either. A payment is acknowledged only after it is recorded; if recording fails the answer is 503 so Safaricom may redeliver. A redelivery is recognised (fast path: a 24 h Redis marker; authoritative: the unique receipt number).
- **Registering the URLs.** Daraja must be told where to send each till's payments, once per shortcode, by the holder of that shortcode's Daraja app: `sokotool register-c2b <shortcode>` (reads the same `MPESA_*` variables and registers the confirmation and validation URLs above, response type `Completed`, via Daraja's v2 register-URL API). Run it again if the URLs or secret change.
- The phone number arrives masked (v1) or hashed (v2); it is stored as received and never used to contact anyone.

## Setup

1. Create a Daraja app at https://developer.safaricom.co.ke and note the **consumer key**, **consumer secret**, and, for the sandbox, the test **shortcode** (174379) and **passkey**.
2. Set the variables below on the **api** and the **scheduler** (compose passes them through from `.env`). All six must be set together; setting only some stops the service at start so a typo cannot silently disable payments.

| Variable | Meaning |
|---|---|
| `MPESA_ENV` | `sandbox` (default) or `production`; production requires an https callback |
| `MPESA_CONSUMER_KEY`, `MPESA_CONSUMER_SECRET` | from the Daraja portal |
| `MPESA_PASSKEY`, `MPESA_SHORTCODE` | the shortcode that receives money, and its passkey |
| `MPESA_CALLBACK_BASE` | the API's **public** base URL, e.g. `https://api.example.com`. Safaricom must be able to reach it; locally use a tunnel |
| `MPESA_CALLBACK_SECRET` | 24-128 characters of `[A-Za-z0-9_-]`; becomes the callback URL's last segment (`openssl rand -hex 16`) |
| `MPESA_ACTIVATION_FEE_KES` | default `100` (api) |
| `WALLET_LEAD_FEE_KES` | default `20`: what a lock holds when no amount is given (api) |
| `INTERNAL_API_TOKEN` | enables the internal lock/capture/release routes (api), at least 24 characters |

3. Register the callback URL with Safaricom as required for your shortcode; it is `MPESA_CALLBACK_BASE` + `/v1/payments/mpesa/callback/` + your secret. It is sent with every STK request, so for the sandbox nothing is registered separately.
4. **Going live:** apply for Go-Live on the portal, switch `MPESA_ENV=production`, use the production shortcode, passkey and credentials, and an https callback.

Without these variables the API still runs; top-ups and activation answer 503 `payments_unavailable`, the callback answers 404, and reconciliation is skipped.

## Limits worth knowing

- Safaricom's sandbox allows only a handful of requests a minute. The client retries a 429 twice with backoff (0.5 s, 1 s) before answering the seller 503 `payments_busy`.
- Daraja access tokens last an hour; the client caches one and renews it a minute early (and once on a 401).
- Errors from Safaricom are logged but never returned to the client, and no credential or phone number appears in an error message or in `GET /v1/payments/{id}`.

## Not verified

- **No live Daraja call has been made.** The client and the callback handling are tested against fakes built from Safaricom's documented request and response shapes (including the "being processed" query answer, `500.001.1001`, and result codes arriving as strings in the query but numbers in the callback). Run a sandbox top-up end to end before relying on them; the likeliest differences are small field-format ones.
- Callbacks are not restricted to Safaricom's published IP ranges, only to the secret URL. Restricting them at your edge is a cheap extra layer.
- The internal wallet routes share `INTERNAL_API_TOKEN` with the materializer's state API and are served by the public API; block `/v1/wallet/lock`, `/capture` and `/release` at the edge, or call them only from inside your network.
- **C2B** (above) is likewise untested against Safaricom. A shop's own till can only report to SokoFiti if its Daraja shortcode is under an app whose credentials SokoFiti holds, or if the shop registers the URLs itself; decide how shops will be onboarded onto this before launch.
