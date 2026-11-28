package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"crypto/sha256"
	"encoding/hex"

	"github.com/dericbi/sokofiti/backend/internal/deck"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

const (
	deckCacheTTL  = 60 * time.Second
	servedTTL     = time.Hour
	organicPool   = 100
	globalPool    = 200
	newPool       = 20
	locationRound = 1000.0 // cache keys use 3 decimals (~100 m) so nearby requests share a deck
)

// card is what the buyer app renders. It deliberately omits slot type, score and boost.
type card struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	PriceCent int64          `json:"price_cents"`
	Category  string         `json:"category"`
	Condition string         `json:"condition"`
	DistanceM int            `json:"distance_m"`
	ImageURL  string         `json:"image_url"`
	Shop      map[string]any `json:"shop"`
	// Discount is the buyer's member-discount view; it is attached to every response and never cached.
	Discount *store.Discount `json:"discount,omitempty"`
}

type deckResponse struct {
	DeckID     string `json:"deck_id"`
	Cards      []card `json:"cards"`
	NextCursor string `json:"next_cursor"`
}

func parseCoord(q map[string][]string, key string, lo, hi float64) (float64, bool) {
	vals := q[key]
	if len(vals) != 1 {
		return 0, false
	}
	v, err := strconv.ParseFloat(vals[0], 64)
	if err != nil || math.IsNaN(v) || v < lo || v > hi {
		return 0, false
	}
	return v, true
}

// GET /v1/deck?lat=&lng=&radius=&cursor=
// The buyer's position is used for this request only and is never stored or logged.
func (s *Server) getDeck(w http.ResponseWriter, r *http.Request, p principal) {
	q := r.URL.Query()
	lat, okLat := parseCoord(q, "lat", -90, 90)
	lng, okLng := parseCoord(q, "lng", -180, 180)
	if !okLat || !okLng || (lat == 0 && lng == 0) {
		badRequest(w, "lat and lng are required")
		return
	}
	radius := 0
	if v := q.Get("radius"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || !materialize.BuyerRadii[n] {
			badRequest(w, "radius must be 500, 1000, 2000, 5000 or 10000")
			return
		}
		radius = n
	} else {
		u, err := s.Store.UserByID(r.Context(), p.UserID)
		if err != nil {
			unauthorized(w, "account no longer exists")
			return
		}
		radius = u.RadiusM
	}
	cursor := q.Get("cursor")
	if len(cursor) > 64 {
		badRequest(w, "invalid cursor")
		return
	}

	// One deck per ~100 m cell, radius and cursor for 60 s: a retry or double-tap returns the same
	// cards and is not counted as new impressions.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%.0f|%.0f|%d|%s", p.UserID, math.Round(lat*locationRound), math.Round(lng*locationRound), radius, cursor)))
	key := "deck:" + hex.EncodeToString(sum[:16])
	if cached, err := s.Redis.Get(r.Context(), key).Bytes(); err == nil {
		var hit deckResponse
		if json.Unmarshal(cached, &hit) == nil {
			if err := s.attachDiscounts(r.Context(), p.UserID, hit.Cards); err != nil {
				s.Log.Error("deck discounts", "err", err)
				internalErr(w)
				return
			}
			w.Header().Set("X-Cache", "hit")
			writeJSON(w, http.StatusOK, hit)
			return
		}
	}

	served, _ := s.Redis.SMembers(r.Context(), "served:"+p.UserID).Result() // best effort: a Redis miss only risks a repeat card
	base := store.DeckQuery{Lat: lat, Lng: lng, RadiusM: radius, BuyerID: p.UserID, Exclude: served}
	global, err1 := s.Store.DeckCandidates(r.Context(), withLimit(base, globalPool, nil))
	fresh, err2 := s.Store.DeckCandidates(r.Context(), withLimit(base, newPool, func(d *store.DeckQuery) { d.NewOnly, d.NewLimit = true, deck.DefaultParams().NewImpressionLimit }))
	// The organic pool is the nearest organic listings. When every nearby listing is organic it is
	// simply the nearest of the global pool, so the second scan is skipped; it only runs when
	// non-organic (indexed) listings are mixed in and could crowd organic ones out of the global pool.
	organic, err3 := organicFrom(global), error(nil)
	if organic == nil {
		organic, err3 = s.Store.DeckCandidates(r.Context(), withLimit(base, organicPool, func(d *store.DeckQuery) { d.OrganicOnly = true }))
	}
	if err := errors.Join(err1, err2, err3); err != nil {
		s.Log.Error("deck query", "err", err)
		internalErr(w)
		return
	}

	rows := map[string]store.DeckRow{}
	toCands := func(in []store.DeckRow) []deck.Candidate {
		out := make([]deck.Candidate, len(in))
		for i, x := range in {
			rows[x.ListingID] = x
			out[i] = x.Candidate
		}
		return out
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	slots := deck.Assemble(deck.Input{Organic: toCands(organic), Global: toCands(global), New: toCands(fresh),
		RadiusM: float64(radius), Now: s.Now(), Seed: int64(h.Sum64()) ^ s.Now().Unix()/60, Params: deck.DefaultParams()})

	resp := deckResponse{DeckID: event.NewUUID(), Cards: make([]card, 0, len(slots))}
	if len(slots) == 0 {
		writeJSON(w, http.StatusOK, resp) // nothing nearby: not cached, so new listings show up at once
		return
	}
	audit := make([]map[string]any, 0, len(slots))
	ids := make([]any, 0, len(slots))
	for _, sl := range slots {
		row := rows[sl.ListingID]
		resp.Cards = append(resp.Cards, card{ID: row.ListingID, Title: row.Title, PriceCent: row.PriceCents, Category: row.Category,
			Condition: row.Condition, DistanceM: int(math.Round(row.DistanceM/10) * 10), ImageURL: "/v1/listings/" + row.ListingID + "/image",
			Shop: map[string]any{"name": row.ShopName, "verified": row.SellerVerified}})
		audit = append(audit, map[string]any{"listing_id": sl.ListingID, "seller_id": sl.SellerID, "slot_type": sl.Type,
			"score": round4(sl.Score), "boost_applied": round4(sl.BoostApplied), "new_listing": sl.New})
		ids = append(ids, sl.ListingID)
	}
	resp.NextCursor = resp.DeckID

	// The audit event counts impressions. A buyer must never be blocked by it: if it cannot be
	// recorded, serve the deck anyway and log loudly.
	if _, err := s.Emitter.Emit(r.Context(), "deck.assembled", s.actor(p, "buyer"), event.Subject{ID: resp.DeckID, Type: "deck"},
		map[string]any{"slots": audit}); err != nil {
		s.Log.Error("deck audit not recorded", "deck", resp.DeckID, "err", err)
	}
	if err := s.Redis.SAdd(r.Context(), "served:"+p.UserID, ids...).Err(); err == nil {
		s.Redis.Expire(r.Context(), "served:"+p.UserID, servedTTL)
	}
	if body, err := json.Marshal(resp); err == nil { // cached without discounts: those are per-buyer and must be read fresh
		s.Redis.Set(r.Context(), key, body, deckCacheTTL)
	}
	if err := s.attachDiscounts(r.Context(), p.UserID, resp.Cards); err != nil {
		s.Log.Error("deck discounts", "err", err)
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// organicFrom returns the nearest organicPool rows of global when none of them is non-organic, and
// nil when the organic pool must be queried separately. It is never an empty non-nil slice by accident:
// an empty global pool means there are no listings at all, so the empty result is already correct.
func organicFrom(global []store.DeckRow) []store.DeckRow {
	for _, r := range global {
		if r.Source != "organic" {
			return nil
		}
	}
	if len(global) > organicPool {
		global = global[:organicPool]
	}
	return append([]store.DeckRow{}, global...)
}

func withLimit(q store.DeckQuery, limit int, f func(*store.DeckQuery)) store.DeckQuery {
	q.Limit = limit
	if f != nil {
		f(&q)
	}
	return q
}

func round4(v float64) float64 { return math.Round(v*1e4) / 1e4 }

var swipeActions = map[string]bool{"right": true, "left": true, "up": true, "down": true}

// POST /v1/swipe — records what a buyer did with a card. It answers immediately (202): the
// effect is applied asynchronously, and the card is already excluded from further decks.
func (s *Server) swipe(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		ListingID string `json:"listing_id"`
		Action    string `json:"action"`
		DeckID    string `json:"deck_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !uuidRe.MatchString(in.ListingID) || !swipeActions[in.Action] || (in.DeckID != "" && !uuidRe.MatchString(in.DeckID)) {
		badRequest(w, "listing_id, action (right|left|up|down) and an optional deck_id are required")
		return
	}
	l, err := s.Store.ListingByID(r.Context(), in.ListingID)
	switch {
	case errors.Is(err, materialize.ErrNotFound), err == nil && (l.Status != "published" || (l.ExpiresAt != nil && !l.ExpiresAt.After(s.Now()))):
		writeErr(w, http.StatusNotFound, "unavailable", "this listing is no longer available")
		return
	case err != nil:
		internalErr(w)
		return
	case l.SellerUserID == p.UserID:
		badRequest(w, "you cannot swipe on your own listing")
		return
	}
	payload := map[string]string{}
	if in.DeckID != "" {
		payload["deck_id"] = in.DeckID
	}
	if _, err := s.Emitter.Emit(r.Context(), "swipe."+in.Action, s.actor(p, "buyer"), event.Subject{ID: l.ID, Type: "listing"}, payload); err != nil {
		s.Log.Error("emit swipe", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "recorded"})
}

// GET /v1/me/interested — live listings the buyer swiped right on.
func (s *Server) interested(w http.ResponseWriter, r *http.Request, p principal) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 || n > 100 {
			badRequest(w, "limit must be 1-100")
			return
		}
		limit = n
	}
	items, err := s.Store.InterestedListings(r.Context(), p.UserID, limit)
	if err != nil {
		s.Log.Error("interested", "err", err)
		internalErr(w)
		return
	}
	views := make([]map[string]any, len(items))
	for i, l := range items {
		views[i] = buyerView(l)
	}
	if err := s.attachViewDiscounts(r.Context(), p.UserID, views); err != nil {
		s.Log.Error("interested discounts", "err", err)
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"listings": views})
}
