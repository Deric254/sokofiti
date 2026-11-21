# Buyer deck (Week 6)

`GET /v1/deck?lat=&lng=&radius=&cursor=` deals 10 cards near the buyer. `POST /v1/swipe` records what they did with each. Every deal and every swipe is an event; counters and the audit trail are derived from them.

## What a deck contains (spec 7.1-7.2)

| Rule | Detail |
|---|---|
| Pattern | positions 1, 4, 7, 10 are **organic** slots; 2, 3, 5, 6, 8, 9 are **global** slots |
| Organic slots | 4 drawn from the nearest 100 organic listings, nearer ones more likely (weighted sampling, still varied) |
| Global slots | the best of the nearest 200 by score = 0.6 x proximity + 0.4 x recency (14-day decay) + boost |
| Boost | contributes at most 0.3, and **never more than proximity + recency already contribute**; boosted cards take at most 30 % of the global slots (1 of 6) |
| Per seller | at most **2** of the 6 global slots |
| New listings | up to **2** listings with fewer than 100 impressions are placed in the first global slots, **ahead of boosted cards** |
| Short supply | an empty slot is filled from the other pool; with fewer than 10 listings in range the deck is shorter |
| Exclusions | the buyer's own shop, anything they swiped, anything dealt to them in the last hour, expired/sold/flagged/deleted listings |

The algorithm is pure and deterministic given a seed (`internal/deck`), tested with targeted cases plus 400 randomised scenarios asserting the invariants above.

## Privacy

The buyer's position is used for the request and **never stored or logged**. The deck audit (`deck_audit`) records deck, buyer, listing, seller, slot type, score, boost applied and new-listing flag: no position (a test asserts the table has no location column). Cards carry price, distance (rounded to 10 m), shop name and a verified flag, and never expose slot type, score, boost or the base price.

## Caching, repeats, impressions

- The same buyer, ~100 m cell, radius and cursor within **60 s** returns the identical deck (`X-Cache: hit`): a retry or double tap is free and **not counted again**.
- Cards dealt are remembered for **1 hour** (Redis set with a TTL), so successive decks never repeat a card even before swipe events are applied. Swiped cards are excluded permanently.
- An impression is counted when a deck is **assembled** with the listing in it (spec), via the `deck.assembled` event, so it is exactly-once like all derived counters.
- Recording the audit event never blocks the buyer: if it fails, the deck is served and the failure is logged.

## Swipes

`POST /v1/swipe {listing_id, action: right|left|up|down, deck_id?}` answers `202` immediately. Right = interested (`GET /v1/me/interested` lists them while live), left = pass, up = viewed details, down = report intent (no report flow yet). One row per buyer and listing holds the latest action; an older event arriving late never overwrites a newer one (tested). `right_swipes` counts a buyer once however many times they repeat it. Own listings, unknown, sold, expired or deleted listings cannot be swiped.

## Performance (measured, with caveats)

20,000 live listings around one point, 400 shops with a skewed number of listings each, in-process against PostgreSQL 16 + PostGIS 3.4 in a shared development sandbox with no tuning. Each figure is the **median of five consecutive decks for the same buyer** (so the already-served list is growing, as it does for a real buyer), and the sandbox is noisy, so ranges are given:

| Radius | Cache miss | Cache hit |
|---|---|---|
| 2 km | about 20-70 ms | about 1 ms |
| 10 km (about 17,000 in range) | about 100-270 ms | about 1 ms |

At 10 km a miss is the global query (about 65-75 ms) plus the new-listings query (about 30 ms); assembly takes under 1 ms and recording the audit event 1-3 ms. The spec's target is under 200 ms cached; hits are far inside it, and a miss is inside it except at the widest radius in a very dense area on a loaded machine. Treat all of this as order-of-magnitude, not a benchmark: production numbers will differ with hardware, network and CockroachDB.

How it got here: the radius test is exact (`ST_DWithin` on a GIST index), but ordering uses a cheap planar approximation and only the nearest few hundred rows pay for an exact distance (an earlier version computed an exact distance for every row in range: 720 ms at 10 km); the organic pool reuses the global scan when every nearby listing is organic; already-served cards are filtered in Go rather than with a growing SQL `<> ALL` list. A latency budget (median miss under 400 ms, hit under 60 ms) is asserted by a test that runs without the race detector (which slows this path by tens of times); CI runs it as a separate step.

## Database

Needs **PostGIS on PostgreSQL** (`CREATE EXTENSION postgis`; use the `postgis/postgis` image). CockroachDB has spatial types and GIST indexes built in and the migration uses only syntax both accept, but it has **not been run on CockroachDB** (same caveat as before). Ordering is only approximate across the antimeridian (radius and reported distances are exact), irrelevant for Kenya.

## Known gaps

- **Boosts, indexed (scraped) vendors and First Dibs** are modelled (`boost_amount`, `source`) and handled by the algorithm and tests, but nothing sets them yet: they arrive in later weeks. The code paths are exercised by synthetic candidates and by a test that marks rows `indexed` directly.
- Every card carries its discount tag ([DISCOUNT.md](DISCOUNT.md)); no premium timing on cards; no report flow behind swipe-down; no dead-stock suggestions yet.
- A card's `next_cursor` is the previous deck id. It only varies the cache key and the sampling seed; progress comes from the served-set, not the cursor.
