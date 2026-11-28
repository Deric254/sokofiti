# The seller wallet (Week 9)

Spec 1.10 (wallet), C1 (event log) and the ledger invariant.

## Model

A seller has two balances, both in cents:

| | meaning |
|---|---|
| `available` (`sellers.wallet_balance_cents`) | can be spent |
| `locked` (`sellers.locked_balance_cents`) | held for a pending deal (a lead fee) |

The source of truth is **`wallet_ledger`**, an append-only list of movements, each with an `available_delta` and a `locked_delta`:

| reason | available | locked | caused by |
|---|---|---|---|
| `topup` | + amount | 0 | a payment completing |
| `lock` | - amount | + amount | `wallet.lock` |
| `capture` | 0 | - amount | `wallet.capture` (the fee is spent) |
| `release` | + amount | - amount | `wallet.release` (the fee is returned) |

(`refund` and `boost_purchase` are allowed in the table for later; nothing writes them yet.)

**The balance columns are never mutated directly.** The materializer appends a ledger row and then recomputes both columns from the ledger's sums, in one transaction, so a replayed or reordered event cannot leave them disagreeing with it. Both columns also carry `CHECK (>= 0)` as a backstop, and each reducer refuses, before writing, any movement that would go below zero.

## Rules enforced where the data is written

- **No overdraft.** A lock is written only if `available >= amount`; otherwise the event leaves no trace (no ledger row, no lock row).
- **One hold per lead.** A lock with a `ref` (the lead id) is refused if the seller already holds that ref, so a retried or duplicated request never takes the fee twice.
- **A hold settles once.** Capture and release act only on a `held` lock and take the amount from the lock row, never from the event.
- **A payment credits once.** The ledger has a unique index on the payment id for top-ups.
- **Concurrent events serialise** per seller (`SELECT ... FOR UPDATE` on the seller row first).

## Lead-fee holds (internal)

Called by the lead flow (not built yet) with the `X-Internal-Token` header (`INTERNAL_API_TOKEN`); without a token configured the routes answer 404.

| | |
|---|---|
| `POST /v1/wallet/lock {seller_id, ref?, amount_cents?}` | holds the fee (default KES 20, `WALLET_LEAD_FEE_KES`). 201 + `{lock, wallet}`; 200 with the same lock if `ref` was already locked; 402 `insufficient_funds` |
| `POST /v1/wallet/capture {lock_id}` | the deal completed: the fee is spent. Repeating is harmless; capturing a released lock is 409 |
| `POST /v1/wallet/release {lock_id}` | no deal: the fee returns to available. Repeating is harmless; releasing a captured lock is 409 |

The API serialises lock decisions per seller with a short Redis lock (`wallet_lock:{seller_id}`, 5 s) and checks the balance first; the reducer's own guard is the real protection. A test fires 12 simultaneous KES 100 locks at a KES 500 wallet: exactly 5 succeed.

A hold nobody settles is **released automatically after 24 hours** by the scheduler (`wallet.release` with reason `timeout`).

## Seller endpoints

- `GET /v1/wallet/balance` -> `{available_cents, locked_cents}`
- `GET /v1/wallet/ledger?reason=&limit=&cursor=` -> `{entries[], next_cursor?}`, newest first, 50 a page (max 100), filterable by reason (screen S8).
- Top-up and activation: [MPESA_INTEGRATION.md](MPESA_INTEGRATION.md).

## The invariant check

Hourly, the scheduler verifies for every seller that `available` and `locked` equal the sums over their ledger, and that `locked` equals the sum of their held locks. Any seller out of balance is logged at error level (`wallet invariant violated`). The check only reads; repairing is a person's decision, though replaying any wallet event for that seller recomputes the columns from the ledger.

## Where this differs from the spec text, and why

| Spec | Built | Why |
|---|---|---|
| `wallet.topup` event credits the wallet | the credit is part of `payment.completed`; `wallet.topup` is accepted but does nothing | completing the payment and crediting the wallet in one transaction makes "paid but not credited" impossible; two events could be separated by a crash |
| "locked never exceeds available" | a lock moves funds out of `available`; the guard is `available >= amount` | the two balances are disjoint, so the literal rule would be meaningless; the intent is no overdraft |
| `payments.trans_id TEXT UNIQUE NOT NULL` | nullable, unique when present | the receipt number is unknown until Safaricom answers; a payment recovered by reconciliation has none |
| daily reconciliation at 02:00 | hourly | a missed callback should not leave a seller waiting a day |

## Not built here

- The lead flow that calls lock/capture/release (the "Request Deal" buyer action, intents) and the premium/boost purchases that would debit the wallet.
- Refunds, withdrawals and any manual adjustment: there is deliberately no way to credit a wallet except a completed payment.
- Safaricom C2B (customers paying a seller's till) and the eTIMS invoice it triggers: Week 10.
