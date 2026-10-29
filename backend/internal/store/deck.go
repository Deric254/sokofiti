package store

import (
	"context"
	"fmt"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/deck"
)

// DeckQuery selects listings near a point for a buyer's deck.
type DeckQuery struct {
	Lat, Lng    float64
	RadiusM     int
	BuyerID     string
	Exclude     []string // listing ids already served to this buyer recently
	OrganicOnly bool
	NewOnly     bool // only listings with fewer than NewLimit impressions, newest first
	NewLimit    int
	Limit       int
}

// DeckRow is a candidate plus what a card needs to render.
type DeckRow struct {
	deck.Candidate
	Title, Category, Condition string
	PriceCents                 int64
	ShopName                   string
	SellerVerified             bool
}

// DeckCandidates returns live, unexpired listings within the radius, nearest first, excluding the
// buyer's own listings, anything they already swiped, and anything in Exclude. The radius test uses
// the spatial index (ST_DWithin on geography); distance is in metres.
func (s *Store) DeckCandidates(ctx context.Context, q DeckQuery) ([]DeckRow, error) {
	query, args := deckSQL(q)
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	skip := make(map[string]bool, len(q.Exclude))
	for _, id := range q.Exclude {
		skip[id] = true
	}
	var out []DeckRow
	for rows.Next() && len(out) < q.Limit {
		var r DeckRow
		var published time.Time
		if err := rows.Scan(&r.ListingID, &r.SellerID, &r.DistanceM, &published, &r.Boost, &r.Source, &r.Impressions,
			&r.Title, &r.Category, &r.Condition, &r.PriceCents, &r.ShopName, &r.SellerVerified); err != nil {
			return nil, err
		}
		if skip[r.ListingID] {
			continue
		}
		r.PublishedAt = published
		out = append(out, r)
	}
	return out, rows.Err()
}

// deckSQL builds the candidate query and its arguments.
func deckSQL(q DeckQuery) (string, []any) {
	const point = `ST_SetSRID(ST_MakePoint($2, $1), 4326)::GEOGRAPHY`
	// The radius test is exact (spatial index). Ordering uses a cheap planar approximation of distance
	// so that only the nearest rows, not every row in range, pay for an exact spherical distance;
	// the distance shown to the buyer is the exact one, computed after the limit. (The planar order
	// is only approximate across the antimeridian, which affects ordering, never the radius.)
	const planar = `((l.lat - $1) * (l.lat - $1) + ((l.lng - $2) * cos(radians($1))) * ((l.lng - $2) * cos(radians($1))))`
	// Already-served listings are removed in Go rather than with "id <> ALL(list)": SQL would test
	// every row in range against a list that grows as a buyer keeps swiping. Fetching len(Exclude)
	// extra rows guarantees the limit can still be met after filtering.
	args := []any{q.Lat, q.Lng, q.RadiusM, q.BuyerID}
	filter := ``
	order := planar + `, COALESCE(l.published_at, l.created_at) DESC, l.id`
	if q.OrganicOnly {
		filter += ` AND l.source = 'organic'`
	}
	if q.NewOnly {
		args = append(args, q.NewLimit)
		filter += fmt.Sprintf(` AND l.impressions < $%d`, len(args))
		order = `COALESCE(l.published_at, l.created_at) DESC, l.id`
	}
	args = append(args, q.Limit+len(q.Exclude))
	query := `SELECT t.id, t.seller_id, ST_Distance(t.location, ` + point + `), t.published, t.boost_amount, t.source, t.impressions,
			t.title, t.category, t.condition, t.display_price_cents, t.shop_name, t.verified
		FROM (SELECT l.id, l.seller_id, l.location, COALESCE(l.published_at, l.created_at) AS published, l.boost_amount, l.source,
				l.impressions, l.title, l.category, l.condition, l.display_price_cents, sl.shop_name, sl.status = 'verified' AS verified
			FROM listings l JOIN sellers sl ON sl.id = l.seller_id
			WHERE l.status = 'published' AND (l.expires_at IS NULL OR l.expires_at > now())
			  AND ST_DWithin(l.location, ` + point + `, $3)
			  AND sl.user_id <> $4
			  AND NOT EXISTS (SELECT 1 FROM swipes w WHERE w.buyer_id = $4 AND w.listing_id = l.id)` + filter + `
			ORDER BY ` + order + fmt.Sprintf(` LIMIT $%d`, len(args)) + `) t
		ORDER BY ` + orderOuter(q.NewOnly)

	return query, args
}

// orderOuter keeps each query's natural order after the exact distance is known.
func orderOuter(newest bool) string {
	if newest {
		return `t.published DESC, t.id`
	}
	return `3, t.published DESC, t.id`
}

// InterestedListings returns live listings the buyer swiped right on, most recent first.
func (s *Store) InterestedListings(ctx context.Context, buyerID string, limit int) ([]Listing, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+listingCols+` FROM swipes w
		JOIN listings l ON l.id = w.listing_id JOIN sellers s ON s.id = l.seller_id
		WHERE w.buyer_id = $1 AND w.action = 'right' AND l.status = 'published' AND (l.expires_at IS NULL OR l.expires_at > now())
		ORDER BY w.at DESC LIMIT $2`, buyerID, min(max(limit, 1), 100))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
