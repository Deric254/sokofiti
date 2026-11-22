# Till payments, inventory and eTIMS invoices (Week 10)

Spec 1.9 (Lipa na M-Pesa ledger sync and eTIMS automation) and the eTIMS integration notes. SokoFiti never talks to KRA itself: it sends each sale to a **KRA-approved eTIMS integrator**, which signs it.

## The flow

```
customer pays the shop's till        Safaricom                 SokoFiti API                       scheduler job (every 60 s)
   (account no. = "TV001")  ------>  C2B confirmation  ---->  POST .../c2b/{secret}/confirmation
                                                               match till -> shop, code -> listing
                                                               emit sale.recorded  ->  ONE transaction:
                                                                 sale row + stock - 1 (+ sold at 0) + invoice row (pending)
                                                                                                  invoice.attempted  (number taken, recorded FIRST)
                                                                                                  POST integrator /invoices/sign
                                                                                                  invoice.signed  (receipt, QR) | deferred | uncertain | failed
```

1. **Setup by the shop** (`PATCH /v1/sellers/me`): `till_number` (the Lipa na M-Pesa till or paybill customers pay, 5-7 digits, one shop per till) and `kra_pin` (the PIN printed on its invoices, e.g. `P051234567K`). `PUT /v1/listings/{id}/stock` sets `quantity` (default 1) and `short_code` (1-12 letters, digits or hyphens, unique per shop, case-insensitive): the text a customer types as the M-Pesa *account number* to say what they are paying for.
2. **A customer payment** arrives at the C2B webhook (see [MPESA_INTEGRATION.md](MPESA_INTEGRATION.md)). The till identifies the shop; the account number identifies the listing within that shop. With no till in the notification, the code must name exactly one listing across all shops.
3. **One transaction** records the sale, takes one from stock (marking the listing `sold` when it was the last) and queues the invoice. If anything fails, none of it happens.
4. **The invoice job** (scheduler) sends queued invoices to the integrator, one shop at a time and in order.

## Payments that do not fit

Money is never refused or dropped.

- **Unknown account number, or no stock left**: an unknown reference leaves the sale `unmatched` (kept, visible to the shop in `GET /v1/sales?status=unmatched`, no stock moved, no invoice). The shop assigns it by hand with `POST /v1/sales/{id}/assign {listing_id}` (its own listings only), which then does everything a matched payment does. A payment for an item already **out of stock** is recorded, invoiced and flagged `oversold`; stock never goes below zero.
- **Unknown till**: kept as an unmatched sale with no shop. Nobody sees it through the API; it is in the `sales` table for you.
- **Redelivery**: the M-Pesa receipt number is unique, and stock moves once per sale, so a payment delivered twice (or by two requests at once) is one sale and one stock movement. Tests cover eight simultaneous deliveries, and twelve simultaneous payments for five items (five sales, seven `oversold`).
- One payment sells **one unit** (the amount is recorded as paid and invoiced as one line at that price).

## The invoice state machine

`pending` -> `sending` -> `generated`, with `failed` and `uncertain` as the two ways out. Every step is an event and only moves forward from the states it can follow (a signed invoice cannot be changed by any later event).

| What happened | Meaning | What the job does |
|---|---|---|
| attempt starts | | records `invoice.attempted` and takes the **trader invoice number** (`INV/2026/0007`, per shop and year) **before** sending. If the attempt cannot be recorded, nothing is sent |
| signed | receipt number, signature and QR link returned | `generated`; the shop sees them in `GET /v1/invoices/{id}` |
| **ConnectionFailed** (never reached the integrator; 502/503/429) | safe to retry | `pending` again after 1 min, then 5 min; **the number is given back**. After 3 attempts: `failed` |
| **ResponseTimeout** (sent, no usable answer; 500/504; dropped connection) | may or may not be signed | `uncertain`, **keeps its number**; re-sent **once**, unchanged, after 2 minutes. Still no answer: stays `uncertain` for a person |
| **Duplicate** (on the re-send) | the integrator already has it | fetches the receipt by trader number and marks it `generated`. If that fails it stays `uncertain` |
| **InvalidData / Device / Request** | retrying cannot help (bad data, unconfigured device, KRA rejected it) | `failed` with the reason; number given back. The shop fixes the cause and calls `POST /v1/invoices/{id}/retry` |
| no KRA PIN on the shop | | `failed` ("add your KRA PIN") without calling the integrator; set it and retry |
| process died mid-send | found `sending` after 5 min | treated as `uncertain` |

The result: **an invoice is never signed twice, and the numbers of signed invoices have no gaps** (a failed attempt never uses up a number; one in doubt holds its number until resolved). Shops are served independently, in the order the sales were made; two replicas never send one shop's invoices at once (a short Redis claim).

## Configuration (scheduler)

| Variable | Meaning |
|---|---|
| `ETIMS_INTEGRATOR_URL`, `ETIMS_INTEGRATOR_API_KEY` | the integrator's base URL (https; http only for localhost) and key, sent as a bearer token. Set both or neither: unset, invoices **queue as `pending`** and are sent once configured |
| `ETIMS_TAX_RATE` | VAT percentage on every line, default `16`. The amount the customer paid is treated as tax-inclusive |
| `ETIMS_FLUSH_INTERVAL` | how often the job runs, default `60s` |

## Seller endpoints

| | |
|---|---|
| `PATCH /v1/sellers/me` | now also `till_number`, `kra_pin` (`""` clears). 409 if the till belongs to another shop |
| `PUT /v1/listings/{id}/stock` | `{quantity?, short_code?}`; 409 for a duplicate code or a sold/expired listing |
| `GET /v1/sales?status=completed\|unmatched&limit&cursor` | each sale with its invoice status |
| `POST /v1/sales/{id}/assign` | `{listing_id}` |
| `GET /v1/invoices?status=&limit&cursor`, `GET /v1/invoices/{id}` | incl. `failed` ones with `last_error` |
| `POST /v1/invoices/{id}/retry` | failed only; one in doubt cannot be re-sent by hand (409) |

## What you must do before this works for real

1. **Choose and contract an eTIMS integrator** (this is a business step, not code). The client in `internal/etims` follows the generic OSCU-style pattern from the project notes: `POST {url}/invoices/sign` with `{trader_invoice_no, seller_pin, confirmed_at, payment_type, lines[{item_code, item_name, quantity, unit_price, tax_rate}]}`, answering `{invoice_no, receipt_signature, qr_url, internal_data}`, and `GET {url}/invoices/{trader_invoice_no}`. Error answers may carry `{"error":{"type":"InvalidDataError"|"ConnectionFailedError"|"ResponseTimeoutError"|"DeviceError"|"RequestError"|"DuplicateInvoiceError"}}`; otherwise the HTTP status decides. **Every real integrator differs.** Adapt the request/response shapes and `classify` in `internal/etims/etims.go`: that is the only integrator-specific place.
2. Each shop needs its **own KRA PIN** registered with the integrator, and a registered till.
3. Register the C2B URLs for each shop's till/paybill with Daraja (`sokotool register-c2b <shortcode>`).

## Not built / not verified

- **Nothing has been run against a real integrator or Daraja C2B.** All of it is tested against fakes of the shapes above.
- **Buyer receipts**: the signed invoice (number, signature, QR link) is stored and shown to the shop. Delivering it to the paying customer is not built: Daraja gives only a masked (v1) or hashed (v2) phone number, so there is nothing to SMS, and a C2B customer has no SokoFiti account.
- Item codes are a placeholder (`SOKO` + the listing id's first 8 hex digits); KRA's classification codes need a mapping. Every line uses one VAT rate; nil-rated, exempt and turnover-tax shops are not distinguished. No customer PIN, credit notes or refunds.
- Stock is per listing, one unit per payment. Multi-quantity purchases, partial payments and overpayments are recorded as paid and invoiced as one line.
- Unmatched payments with no known till are not visible through any API.
- C2B payments are **not** credited to the SokoFiti wallet: that money goes to the shop's own till, not to SokoFiti (the spec's "update wallet_ledger" does not apply to it).
