# LLM providers: free first, paid as fallback

Photo enrichment (title, description, category, condition) uses a vision-capable LLM. SokoFiti does not depend on one vendor: the verifier tries an **ordered chain** of providers and uses the first that is healthy, within its daily cap, and answers. Put free providers first and paid providers last.

```
LLM_PROVIDERS=gemini,groq,openrouter,deepseek,anthropic
                └──────── free ───────┘└──── paid ────┘
```

## Supported providers

One adapter speaks the OpenAI chat-completions protocol (most providers implement it); a second speaks Anthropic's native Messages API.

| Name | Adapter | Tier (default) | Default model | Notes |
|---|---|---|---|---|
| `gemini` | OpenAI-compatible | free | `gemini-2.5-flash` | Google AI Studio key |
| `groq` | OpenAI-compatible | free | `meta-llama/llama-4-scout-17b-16e-instruct` | |
| `openrouter` | OpenAI-compatible | free | `google/gemma-3-27b-it:free` | no JSON mode by default |
| `mistral` | OpenAI-compatible | free | `pixtral-12b-2409` | |
| `cloudflare` | OpenAI-compatible | free | `@cf/meta/llama-3.2-11b-vision-instruct` | you must set `LLM_CLOUDFLARE_BASE_URL` (contains your account id) |
| `ollama` | OpenAI-compatible | free (self-hosted) | `llama3.2-vision` | no key; `http://localhost:11434/v1` |
| `deepseek` | OpenAI-compatible | paid | **none: you must set it** | choose a model that accepts images; the code does not guess |
| `openai` | OpenAI-compatible | paid | `gpt-4o-mini` | |
| `together` | OpenAI-compatible | paid | **none: you must set it** | |
| `anthropic` | native | paid | `claude-haiku-5-5` | system prompt marked cacheable |
| *any other name* | set `LLM_<NAME>_KIND=openai\|anthropic` | paid | set `..._MODEL` | plus `..._BASE_URL` |

> **Verify these defaults.** Model names and free-tier terms change often and I could not check them against live services. Every default is overridable and none is a promise that the model exists or accepts images today. A wrong name fails over to the next provider (it is a 400/404), so it costs nothing but a log line; the chain error shows which provider and why.

## Settings (per provider `<NAME>` upper-case, `-` → `_`)

| Variable | Meaning |
|---|---|
| `LLM_<NAME>_API_KEY` | required unless the provider is keyless (ollama) |
| `LLM_<NAME>_MODEL`, `_BASE_URL` | override the preset |
| `LLM_<NAME>_TIER` | `free` or `paid`: decides whether `LLM_ALLOW_FREE=false` drops it |
| `LLM_<NAME>_JSON_MODE` | send `response_format: json_object` (default per preset) |
| `LLM_<NAME>_DAILY_LIMIT` | max requests per UTC day across all replicas (0/unset = unlimited) |
| `LLM_ALLOW_FREE` | default `true` in development, **`false` in production** |

Misconfiguration is an error at startup, never a silent skip: unknown provider without `KIND`, missing key, a key sent over plain `http` (except loopback), a chain emptied by `LLM_ALLOW_FREE=false`.

## Failover behaviour

| Situation | What happens |
|---|---|
| 429 rate limit | provider cools down for `Retry-After` (default 60 s, max 15 min); next provider tried |
| 5xx / timeout / network | next provider now; after 3 consecutive failures the provider is skipped for 30 s; the failed call does not consume daily quota |
| 401 / 403 | provider disabled for 10 min and an ERROR is logged (bad key); next provider tried |
| 400 / 404 / empty answer | this provider cannot handle the request; next provider tried |
| daily cap reached | provider skipped until the next UTC day |
| everything failed, any of it retryable | capture becomes `pending_enrichment`, retried every 5 min for 1 h, then `enrichment_failed` |
| every provider rejected the request outright | `enrichment_failed` immediately (retrying cannot help) |
| unparseable output | one retry with the reason appended, then flagged for human review |

Every enrichment records `provider`, `model`, `tier`, token usage, **prompt-cache hit tokens**, and which providers failed first, so cost and quality are measurable per provider.

## Privacy and cost: read before enabling free tiers

- **Free tiers often let the provider use your inputs to improve their models.** Seller photos can show interiors, people, documents. The Kenya Data Protection Act applies to personal data in images. That is why production defaults to **no free providers**; enabling them is an explicit decision (`LLM_ALLOW_FREE=true`) that should follow a review of each provider's current terms.
- **Location never leaves the platform.** Photos are re-encoded before sending (longest side 1024 px), which removes all EXIF metadata including the GPS tag; this is covered by a test.
- **Model output is untrusted.** It is validated against the taxonomy and sanitised (no emoji, control characters, length caps); text inside the photo is described, never obeyed. An injection attempt in the description cannot alter category or confidence (tested).
- **Costs are bounded** by per-provider daily caps, by rejecting screen photos *before* any LLM call, and by caching the fixed prompt prefix where the provider supports it.
- Free tiers have rate limits that change without notice and can disappear; the paid tail of the chain is what makes the service dependable. A chain of free providers only is a development setup.

## Example chains

```bash
# Development, zero cost
LLM_PROVIDERS=gemini,groq,ollama
# Staging: free first, a paid safety net
LLM_PROVIDERS=gemini,groq,anthropic        LLM_GEMINI_DAILY_LIMIT=200
# Production: paid only (LLM_ALLOW_FREE defaults to false)
LLM_PROVIDERS=deepseek,anthropic           LLM_DEEPSEEK_MODEL=<a vision-capable model>   LLM_ANTHROPIC_DAILY_LIMIT=20000
```
