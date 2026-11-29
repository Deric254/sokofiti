# Search, embeddings and the natural-language finder (Week 7)

Spec 3.4 (Natural Language Solutions Finder), 3.5 (similar items) and G2-G4.

## How a search runs

`POST /v1/search {query, lat, lng, radius?}`

1. **Two things start at once**, each with a 1.5 s budget, each optional:
   - the **query parser** (the shared LLM chain, same `LLM_*` settings as the verifier) turns "a cheap secondary screen for my salon CCTV, under 15k" into `{category, subcategory, use_case, price_min, price_max, condition, keywords}`. Its output is untrusted: it is validated against the taxonomy, prices are bounded, the shopper's text is only ever in the user turn, and an invalid reply is retried once and then ignored;
   - the **query embedding** (BGE-small-en-v1.5, 384-d, with the model's retrieval prefix for short queries).
   Both are cached in Redis for 24 h by normalised query, so a popular search never waits on a provider. A provider that is slow, down, over quota or unconfigured is skipped; the search still answers.
2. **Vector search**: listings within the radius (spatial index), by cosine distance, restricted to vectors from the same model. Parsed price bounds are hard filters on the buyer-facing price. Candidates below similarity 0.5 are dropped.
3. **Ranking**: `similarity x proximity x recency`, nudged by how well a listing matches the parsed category, condition and keywords (a tie-breaker; it never overturns a large similarity gap). Proximity and recency are floored (0.2, 0.3) so a very relevant item that is far or old is demoted, never erased.
4. **Fallback** when there are no vector results (or no embedder): trigram similarity on the title (tolerates typos) or any query word contained in the title or description, scored by `search.TextScore`, minimum 0.2.
5. Up to **20 cards** (same shape as the deck). `source` is `vector`, `fts` or `none`. With no results the response carries `suggestions`: the matched category's subcategories, or queries other buyers commonly make.
6. The search is logged (`search.executed` -> `search_log`) for analytics and the demand-deficit tracker: query, parsed attributes, result count, source, latency. **Position is logged only as a ~1 km cell and only if the buyer has granted analytics consent**; the exact position is never stored.

Own listings are never returned. Rate limit: 30 searches a minute per buyer.

## Embeddings

A vector is **derived data**: `listings.embedding` (+ `embedding_model`, `embedding_md5`) is computed from `title + " " + description` by the **scheduler**'s indexer every `EMBED_INTERVAL` (default 30 s). A listing is re-embedded when it has no vector, the model changed, or its text changed (the md5 differs); a vector is only stored if the text still hashes to what was embedded, so an edit made in flight can never leave a stale vector. One listing the provider rejects is skipped for that pass and cannot block the rest. Only published listings are embedded. Nothing here is a source of truth: drop the columns and the indexer rebuilds them.

There is deliberately **no ANN index**: every query first restricts to the buyer's radius with the spatial index and sorts that small set exactly (see migration 0007).

## Configuration

| Variable | Used by | Meaning |
|---|---|---|
| `EMBED_PROVIDERS` | api, scheduler | `huggingface`, `cloudflare` or both, in priority order. **Unset = semantic search off** (text matching only). Misconfiguration refuses to start. |
| `EMBED_HUGGINGFACE_API_KEY` (`_ENDPOINT`) | api, scheduler | the endpoint default is Hugging Face's documented router URL, which they have changed before |
| `EMBED_CLOUDFLARE_ACCOUNT_ID`, `EMBED_CLOUDFLARE_API_KEY` | api, scheduler | Workers AI, same model |
| `EMBED_INTERVAL` | scheduler | indexing pass interval, default `30s` |
| `LLM_*` | api | the query parser; unset or all free tiers disallowed = queries are searched unparsed |

Both providers must serve the same model; vectors from different models are never mixed.

## Similar items and "also viewed"

- `GET /v1/listings/{id}/similar`: live listings within 2 km whose vector is within cosine distance 0.3 (similarity above 0.7), nearest in meaning first, up to 10 (G4).
- `GET /v1/listings/{id}/also-viewed`: live listings within 5 km that at least 2 different buyers showed interest in (swiped right or up) within a day of showing interest in this one, most shared first, up to 10.

## Where this differs from the spec text, and why

| Spec | Built | Why |
|---|---|---|
| `POST /v1/search {query, radius}` | also needs `lat`, `lng` | a radius means nothing without a position; used for this request only |
| `embedding <-> q < 0.3` | cosine distance `<=>` < 0.3 | on unit vectors `<->` (Euclidean) < 0.3 means similarity above 0.955, which returns near-duplicates only |
| "viewed together ... interactions table, same session" | right/up swipes by the same buyer within 24 h, at least 2 buyers | the interactions table does not exist yet; swipes are the recorded interest |
| DeepSeek V4.1-Flash parser | the configurable LLM chain | the platform already fails over between providers; DeepSeek can be one of them |
| FTS fallback "with pg_trgm" | trigram on the title + substring match on title/description | substring matching is what the Go scoring uses too, and measured 2x faster than on-the-fly `to_tsvector` |
| Embedding generation as an event-log consumer | scheduler job | vectors are rebuildable derived data; no new topic or consumer group is needed |

## Not yet verified

- The similarity floors (0.5 vector, 0.2 text) and the 0.3 similar-items distance are starting points tuned on synthetic data. Re-tune them on real queries and listings.
- Parser accuracy ("> 90 % of queries parsed to attributes") cannot be measured without real queries and a live provider.
- No live Hugging Face or Cloudflare call has been made; both adapters are tested against fakes of their documented response shapes.
- Latency (spec: under 500 ms), measured with 20,000 listings and a stand-in embedder: vector path 25-170 ms (2 km / 10 km radius). The text fallback is 8-35 ms at 2 km but **110-750 ms at 10 km when about 16,000 listings all match** (the upper end on a single slow vCPU), so on weak hardware that one worst case can exceed the 500 ms target; it is a path that only runs when embeddings are unavailable, and CI only guards it against a lost index (1.5 s). A cold query also pays for the parser and embedding provider calls, bounded at 1.5 s; cached queries do not.
- pgvector (`<=>`), `pg_trgm` and spatial queries are verified on PostgreSQL, the only supported database.
