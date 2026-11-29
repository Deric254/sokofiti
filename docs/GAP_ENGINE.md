# The supply-demand gap engine and the deficit tracker (Week 11)

Spec 4.2 / C4 (demand-truth), 5B.4 (deficit tracker) and the analytics sections. This is the "demand truth" the platform sells: where buyers are looking for something that few or no listings offer.

## The measure

Every 15 minutes the scheduler computes, for each **(area, category, price bracket)**:

```
demand    = searches_7d + right_swipes_7d + intent_requests_7d
supply    = live listings
gap       = demand - supply
gap_index = gap / max(demand, 1)        (1 = nobody sells it; 0 = balanced; negative = oversupplied)
```

- **Area**: a square of the map about 5.5 km on a side (5 x 5 of the 0.01-degree cells that search locations are already rounded to). An area id is `"i:j"`, e.g. Nairobi CBD is `-26:736`. There is **no neighbourhood gazetteer yet**, so this grid stands in for "neighbourhood"; each answer carries the area's centre for drawing it on a map.
- **Price bracket**: KES `lt_1k`, `1k_5k`, `5k_20k`, `20k_100k`, `gte_100k`, plus `any` (every price). A search is placed by the budget it named (its maximum, else its minimum); a search that named none counts only in `any`. A swipe or listing is placed by its buyer-facing price. The `any` row of a (area, category) is the sum of everything there.
- **What counts as demand, and what does not**
  - A **search** counts only if it has a location and a recognised category. Its location is the ~1 km cell that is recorded **only for buyers who granted analytics consent**; searches without one, or that the parser could not categorise, cannot be placed and are left out.
  - A **right or up swipe** counts where the *listing* is, so it needs no buyer location: every buyer's swipe counts. Left swipes do not.
  - **Deal requests** (`intent_requests`) do not exist yet and contribute 0.
  - Supply is published, unexpired listings; sold, expired and draft ones do not count.
- **Trend**: `increasing`, `stable` or `decreasing`, comparing the index with the most recent snapshot between 3 hours and 2 days old: more than 0.05 apart is a move.

## Snapshots and alerts

- Each run records its rows in `gap_snapshots` (cells with demand of at least 5), for trend analysis, and forgets snapshots older than 90 days. It is derived data and can be rebuilt.
- A cell with `gap_index > 0.7` **and** `demand > 50` raises an alert, with a recommendation ("Import opportunity: 200 buyers searching or saving Electronics, 0 listings." or "High deficit: ... only 4 listings."). Both thresholds are configurable on the scheduler: `GAP_ALERT_INDEX`, `GAP_ALERT_DEMAND`.
- Alerts are state, changed by events: `gap.alert_triggered` opens one (and refreshes its figures at most hourly while it stays open), `gap.alert_resolved` closes it when the gap closes. A gap that returns is a **new** alert, never the old one reopened; the database allows only one open alert per cell. Replicas never compute the same 15-minute window twice (a short Redis claim).
- **Delivery**: the "dashboard notification" is the alerts endpoint below. Email, SMS and webhooks to subscribers arrive with the corporate tiers; the events they would subscribe to already exist.

## Endpoints (owner dashboards)

All answer only to `X-Internal-Token: <INTERNAL_API_TOKEN>`; without a token configured they do not exist (404). Corporate access with tiers and API keys is a later week.

| | |
|---|---|
| `GET /v1/insights/gaps` | the latest computation, biggest gap first. `?area=&category=&price_bracket=&min_gap_index=&min_demand=&limit=` (limit 1-500, default 100). Each row: area and centre, category, bracket, `searches`, `swipes`, `intents`, `supply`, `demand`, `gap`, `gap_index`, `trend`, `recommendation`; plus `computed_at` |
| `GET /v1/insights/gaps/history` | one cell over time: `?area=&category=&price_bracket=any&days=7` (1-90) -> `{points[{at, searches, swipes, intents, supply, demand, gap_index, trend}]}` |
| `GET /v1/insights/alerts` | `?status=open\|resolved&limit` (1-200) |
| `GET /v1/insights/deficit` | the deficit tracker, below |

## The deficit tracker

`GET /v1/insights/deficit?days=7&area=&min_users=3&limit=100&format=json|csv` lists the searches that returned **nothing**, grouped by query text (case-insensitive) and area, most frequent first, each with its count, number of different buyers, last time seen, and the category the parser most often gave it. Searches that carried no location are listed with no area.

- **Privacy floor**: a query appears only if at least **3 different buyers** made it, and `min_users` can only raise that. A search is personal until several people make it; the dashboards must not show one person's query as "demand".
- **CSV export** (`format=csv`): search text is typed by strangers, and a cell starting with `=`, `+`, `-`, `@`, a tab or a carriage return is a formula in Excel and Google Sheets. Every such cell is prefixed with `'`, and the rest is standard CSV quoting.

## Where this differs from the spec text, and why

| Spec | Built | Why |
|---|---|---|
| per **neighbourhood** | per ~5.5 km grid area | no neighbourhood data exists; the grid is consistent with the consented ~1 km search cells |
| demand includes `intent_requests_7d` | always 0 | buyer intents (Request Deal) are not built yet |
| deficit tracker "Create listing" action (a draft for the seller to fill) | not built | a listing needs a live photo (proof of presence); a draft cannot be created without one. The tracker is data and CSV; the seller app can deep-link a suggestion |
| alerts by email / webhook | dashboard endpoint only | needs corporate subscriptions and delivery channels (later) |

## Not verified

- The thresholds (0.7, 50, 5), the 5.5 km area size and the price brackets are the spec's or reasonable defaults; none has been tuned on real searches. With real volumes expect to adjust them.
- The queries (`DISTINCT ON`, JSON paths, PostGIS casts) are tested on PostgreSQL, the only supported database.
- Cost at scale is unmeasured: each run scans a week of `search_log` and `swipes`. Fine for an MVP; at volume, precompute into ClickHouse or add partial indexes.
