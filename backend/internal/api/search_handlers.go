package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dericbi/sokofiti/backend/internal/embed"
	"github.com/dericbi/sokofiti/backend/internal/enrich"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/search"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

const (
	searchResults   = 20
	searchPool      = 60 // candidates fetched before ranking
	searchPerMinute = 30
	// Minimum cosine similarity for a vector hit and minimum text score for a fallback hit. They are
	// starting points calibrated on synthetic data; tune them against real queries once there are some.
	vectorMinSimilarity = 0.5
	textMinSimilarity   = 0.2
	// Each dependency (query parser, query embedding) gets this long; a slow or failed one is skipped
	// and the search carries on without it.
	searchDepBudget = 1500 * time.Millisecond
	searchCacheTTL  = 24 * time.Hour

	similarMaxDistance  = 0.3 // cosine distance (similarity above 0.7)
	similarRadiusM      = 2000
	alsoViewedRadiusM   = 5000
	alsoViewedMinBuyers = 2
	relatedLimit        = 10

	suggestionLimit = 8
	suggestMinUsers = 3 // a query is suggested to others only after this many different buyers made it
)

// cardOf renders a search row the same way the deck renders its cards.
func cardOf(r store.SearchRow) card {
	return card{ID: r.ID, Title: r.Title, PriceCent: r.PriceCents, Category: r.Category, Condition: r.Condition,
		DistanceM: int(math.Round(r.DistanceM/10) * 10), ImageURL: "/v1/listings/" + r.ID + "/image",
		Shop: map[string]any{"name": r.ShopName, "verified": r.SellerVerified}}
}

func cacheKey(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return prefix + ":" + hex.EncodeToString(sum[:16])
}

// analyse parses the query and embeds it at the same time. Either may be unavailable (not
// configured, slow, failing, over its quota); the search then simply runs without it. Results are
// cached for a day by normalised query, so popular searches never wait on a provider.
func (s *Server) analyse(ctx context.Context, query string) (search.Parsed, string) {
	ctx, cancel := context.WithTimeout(ctx, searchDepBudget)
	defer cancel()
	norm := search.NormalizeQuery(query)
	var (
		parsed search.Parsed
		vector string
		wg     sync.WaitGroup
	)
	if s.Parser != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := cacheKey("sparse", norm)
			if raw, err := s.Redis.Get(ctx, key).Bytes(); err == nil && json.Unmarshal(raw, &parsed) == nil {
				return
			}
			p, err := search.Parse(ctx, s.Parser, query)
			if err != nil {
				if !errors.Is(err, search.ErrUnparseable) && ctx.Err() == nil {
					s.Log.Warn("query parser unavailable", "err", err)
				}
				return
			}
			parsed = p
			if raw, err := json.Marshal(p); err == nil {
				s.Redis.Set(ctx, key, raw, searchCacheTTL)
			}
		}()
	}
	if s.Embedder != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := cacheKey("semb", s.Embedder.Model(), norm)
			if lit, err := s.Redis.Get(ctx, key).Result(); err == nil {
				vector = lit
				return
			}
			vecs, err := s.Embedder.Embed(ctx, []string{search.QueryInstruction + query})
			if err != nil || len(vecs) != 1 {
				if ctx.Err() == nil {
					s.Log.Warn("query embedding unavailable; using text search", "err", err)
				}
				return
			}
			vector = embed.VectorLiteral(vecs[0])
			s.Redis.Set(ctx, key, vector, searchCacheTTL)
		}()
	}
	wg.Wait()
	return parsed, vector
}

// POST /v1/search — body {query, lat, lng, radius?}. The position is needed because results are
// limited to the buyer's radius; it is used for this request only. It is logged only as a ~1 km
// cell, and only if the buyer has granted analytics consent.
func (s *Server) search(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		Query  string   `json:"query"`
		Lat    *float64 `json:"lat"`
		Lng    *float64 `json:"lng"`
		Radius *int     `json:"radius"`
	}
	if !decode(w, r, &in) {
		return
	}
	query, ok := cleanText(in.Query, 200)
	if !ok || utf8.RuneCountInString(query) < 2 {
		badRequest(w, "query must be 2-200 characters")
		return
	}
	if in.Lat == nil || in.Lng == nil || math.IsNaN(*in.Lat) || math.IsNaN(*in.Lng) ||
		*in.Lat < -90 || *in.Lat > 90 || *in.Lng < -180 || *in.Lng > 180 || (*in.Lat == 0 && *in.Lng == 0) {
		badRequest(w, "lat and lng are required")
		return
	}
	radius := 0
	if in.Radius != nil {
		if !materialize.BuyerRadii[*in.Radius] {
			badRequest(w, "radius must be 500, 1000, 2000, 5000 or 10000")
			return
		}
		radius = *in.Radius
	} else {
		u, err := s.Store.UserByID(r.Context(), p.UserID)
		if err != nil {
			unauthorized(w, "account no longer exists")
			return
		}
		radius = u.RadiusM
	}
	if allowed, retry, err := s.Limiter.Allow(r.Context(), "search:"+p.UserID, searchPerMinute, time.Minute); err != nil {
		unavailable(w, "temporarily unavailable")
		return
	} else if !allowed {
		rateLimited(w, retry)
		return
	}

	start := s.Now()
	parsed, vector := s.analyse(r.Context(), query)
	q := store.SearchQuery{Lat: *in.Lat, Lng: *in.Lng, RadiusM: radius, BuyerID: p.UserID, Limit: searchPool,
		MinPriceCents: kesToCents(parsed.PriceMin), MaxPriceCents: kesToCents(parsed.PriceMax)}

	source, rows, ranked, err := s.runSearch(r.Context(), q, query, vector, parsed, start)
	if err != nil {
		s.Log.Error("search", "err", err)
		internalErr(w)
		return
	}

	cards := make([]card, 0, len(ranked))
	for _, rk := range ranked {
		cards = append(cards, cardOf(rows[rk.ID]))
	}
	if err := s.attachDiscounts(r.Context(), p.UserID, cards); err != nil {
		s.Log.Error("search discounts", "err", err)
		internalErr(w)
		return
	}
	searchID := event.NewUUID()
	resp := map[string]any{"search_id": searchID, "source": source, "results": cards}
	if !parsed.IsEmpty() {
		resp["parsed"] = parsed
	}
	if len(cards) == 0 {
		resp["suggestions"] = s.zeroResultSuggestions(r.Context(), parsed)
	}

	// Logging must never fail a search; if it cannot be recorded, say so loudly and answer anyway.
	payload := map[string]any{"query": query, "parsed": parsed, "result_count": len(cards), "source": source,
		"latency_ms": int(s.Now().Sub(start) / time.Millisecond)}
	if consents, err := s.Store.Consents(r.Context(), p.UserID); err == nil && consents["analytics"] {
		payload["cell"] = fmt.Sprintf("%.2f,%.2f", *in.Lat, *in.Lng)
	}
	if _, err := s.Emitter.Emit(r.Context(), "search.executed", s.actor(p, "buyer"), event.Subject{ID: searchID, Type: "search"}, payload); err != nil {
		s.Log.Error("search not logged", "search", searchID, "err", err)
	}
	writeJSON(w, http.StatusOK, resp)
}

// runSearch answers with vector similarity when there is a query vector and anything clears the
// similarity floor, otherwise with the text fallback.
func (s *Server) runSearch(ctx context.Context, q store.SearchQuery, query, vector string, parsed search.Parsed, now time.Time) (string, map[string]store.SearchRow, []search.Ranked, error) {
	rows := map[string]store.SearchRow{}
	toCands := func(in []store.SearchRow, score func(store.SearchRow) float64) []search.Candidate {
		out := make([]search.Candidate, len(in))
		for i, x := range in {
			rows[x.ID] = x
			out[i] = x.Candidate
			out[i].Similarity = score(x)
		}
		return out
	}
	if vector != "" {
		vq := q
		vq.Vector, vq.Model = vector, s.Embedder.Model()
		got, err := s.Store.SearchVector(ctx, vq)
		if err != nil {
			return "", nil, nil, err
		}
		if ranked := search.Rank(toCands(got, func(x store.SearchRow) float64 { return x.Similarity }), parsed, float64(q.RadiusM), now, vectorMinSimilarity, searchResults); len(ranked) > 0 {
			return "vector", rows, ranked, nil
		}
	}
	tokens := search.Tokens(query, parsed)
	tq := q
	tq.Text, tq.Tokens = query, tokens
	got, err := s.Store.SearchText(ctx, tq)
	if err != nil {
		return "", nil, nil, err
	}
	ranked := search.Rank(toCands(got, func(x store.SearchRow) float64 {
		return search.TextScore(tokens, x.Title, x.Description, x.Similarity)
	}), parsed, float64(q.RadiusM), now, textMinSimilarity, searchResults)
	if len(ranked) == 0 {
		return "none", rows, nil, nil
	}
	return "fts", rows, ranked, nil
}

// kesToCents converts a parsed whole-shilling price to cents; nil means no bound.
func kesToCents(v *float64) int64 {
	if v == nil || *v <= 0 {
		return 0
	}
	return int64(*v) * 100
}

// zeroResultSuggestions are what to try instead: the matched category's subcategories, or what other
// buyers commonly search for. Best effort; an error just means no suggestions.
func (s *Server) zeroResultSuggestions(ctx context.Context, parsed search.Parsed) []string {
	out := []string{}
	if parsed.Category != "" {
		for _, c := range enrich.Taxonomy {
			if c.Name == parsed.Category {
				out = append(out, c.Subs...)
			}
		}
		if len(out) > 5 {
			out = out[:5]
		}
		return out
	}
	if popular, err := s.Store.PopularQueries(ctx, "", suggestMinUsers, 5); err == nil {
		out = append(out, popular...)
	}
	return out
}

// GET /v1/search/suggestions?q= — category names and queries other buyers commonly make.
func (s *Server) searchSuggestions(w http.ResponseWriter, r *http.Request, _ principal) {
	prefix := strings.TrimSpace(r.URL.Query().Get("q"))
	out := []string{}
	if utf8.RuneCountInString(prefix) < 2 {
		writeJSON(w, http.StatusOK, map[string]any{"suggestions": out})
		return
	}
	if _, ok := cleanText(prefix, 50); !ok {
		badRequest(w, "q must be at most 50 characters")
		return
	}
	seen := map[string]bool{}
	add := func(v string) {
		if k := strings.ToLower(v); !seen[k] && len(out) < suggestionLimit {
			seen[k] = true
			out = append(out, v)
		}
	}
	lower := strings.ToLower(prefix)
	for _, c := range enrich.Taxonomy {
		if strings.Contains(strings.ToLower(c.Name), lower) {
			add(c.Name)
		}
		for _, sub := range c.Subs {
			if strings.Contains(strings.ToLower(sub), lower) {
				add(sub)
			}
		}
	}
	popular, err := s.Store.PopularQueries(r.Context(), prefix, suggestMinUsers, suggestionLimit)
	if err != nil {
		s.Log.Error("popular queries", "err", err)
		internalErr(w)
		return
	}
	for _, q := range popular {
		add(q)
	}
	writeJSON(w, http.StatusOK, map[string]any{"suggestions": out})
}

// GET /v1/search/history?limit= — the buyer's own recent distinct queries.
func (s *Server) searchHistory(w http.ResponseWriter, r *http.Request, p principal) {
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 50 {
			badRequest(w, "limit must be 1-50")
			return
		}
		limit = n
	}
	h, err := s.Store.SearchHistory(r.Context(), p.UserID, limit)
	if err != nil {
		s.Log.Error("search history", "err", err)
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": h})
}

// liveListing loads the listing named in the path and answers 404 unless buyers can currently see it.
func (s *Server) liveListing(w http.ResponseWriter, r *http.Request) (store.Listing, bool) {
	return s.liveListingByID(w, r, r.PathValue("id"))
}

// liveListingByID loads a listing by id and answers 404 unless buyers can currently see it.
func (s *Server) liveListingByID(w http.ResponseWriter, r *http.Request, id string) (store.Listing, bool) {
	if !uuidRe.MatchString(id) {
		badRequest(w, "invalid listing id")
		return store.Listing{}, false
	}
	l, err := s.Store.ListingByID(r.Context(), id)
	switch {
	case errors.Is(err, materialize.ErrNotFound):
		notFound(w, "listing not found")
		return store.Listing{}, false
	case err != nil:
		internalErr(w)
		return store.Listing{}, false
	case l.Status != "published" || (l.ExpiresAt != nil && !l.ExpiresAt.After(s.Now())):
		notFound(w, "listing not found")
		return store.Listing{}, false
	}
	return l, true
}

func (s *Server) writeRelated(w http.ResponseWriter, r *http.Request, p principal, rows []store.SearchRow, err error, what string) {
	if err == nil {
		cards := make([]card, 0, len(rows))
		for _, x := range rows {
			cards = append(cards, cardOf(x))
		}
		if err = s.attachDiscounts(r.Context(), p.UserID, cards); err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"listings": cards})
			return
		}
	}
	s.Log.Error(what, "err", err)
	internalErr(w)
}

// GET /v1/listings/{id}/similar — "Similar items nearby" (spec 3.5, G4).
func (s *Server) similarListings(w http.ResponseWriter, r *http.Request, p principal) {
	l, ok := s.liveListing(w, r)
	if !ok {
		return
	}
	rows, err := s.Store.SimilarListings(r.Context(), l.ID, p.UserID, similarMaxDistance, similarRadiusM, relatedLimit)
	s.writeRelated(w, r, p, rows, err, "similar listings")
}

// GET /v1/listings/{id}/also-viewed — "Buyers also viewed" (spec 3.5).
func (s *Server) alsoViewed(w http.ResponseWriter, r *http.Request, p principal) {
	l, ok := s.liveListing(w, r)
	if !ok {
		return
	}
	rows, err := s.Store.AlsoViewed(r.Context(), l.ID, p.UserID, alsoViewedRadiusM, alsoViewedMinBuyers, relatedLimit)
	s.writeRelated(w, r, p, rows, err, "also viewed")
}
