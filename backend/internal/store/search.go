package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/dericbi/sokofiti/backend/internal/search"
)

// SearchRow is a ranked-search candidate plus what a result card needs to render.
type SearchRow struct {
	search.Candidate
	PriceCents     int64
	ShopName       string
	SellerVerified bool
}

// SearchQuery selects live listings near a point. Vector is a pgvector literal (SearchVector);
// Text and Tokens drive the text fallback (SearchText). Tokens must be letters and digits only
// (search.Tokens guarantees it). Price bounds are buyer-facing prices in
// cents; zero means no bound.
type SearchQuery struct {
	Lat, Lng                     float64
	RadiusM                      int
	BuyerID                      string
	Vector, Model                string
	Text                         string
	Tokens                       []string
	MinPriceCents, MaxPriceCents int64
	Limit                        int
}

const (
	searchPoint = `ST_SetSRID(ST_MakePoint($2, $1), 4326)::GEOGRAPHY`
	// liveFilter is what makes a listing visible to buyers; the buyer's own listings are never shown to them.
	liveFilter = `l.status = 'published' AND (l.expires_at IS NULL OR l.expires_at > now())`
	rowCols    = `l.id, ST_Distance(l.location, %s), COALESCE(l.published_at, l.created_at), l.category, l.subcategory, l.condition,
		l.title, l.description, l.display_price_cents, sl.shop_name, sl.status = 'verified'`
)

func scanSearchRows(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}) ([]SearchRow, error) {
	defer rows.Close()
	var out []SearchRow
	for rows.Next() {
		var r SearchRow
		if err := rows.Scan(&r.ID, &r.DistanceM, &r.PublishedAt, &r.Category, &r.Subcategory, &r.Condition,
			&r.Title, &r.Description, &r.PriceCents, &r.ShopName, &r.SellerVerified, &r.Similarity); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func priceFilter(args []any, q SearchQuery) (string, []any) {
	var where string
	if q.MinPriceCents > 0 {
		args = append(args, q.MinPriceCents)
		where += fmt.Sprintf(` AND l.display_price_cents >= $%d`, len(args))
	}
	if q.MaxPriceCents > 0 {
		args = append(args, q.MaxPriceCents)
		where += fmt.Sprintf(` AND l.display_price_cents <= $%d`, len(args))
	}
	return where, args
}

// SearchVector returns the listings nearest to q.Vector by cosine distance, restricted to the radius
// by the spatial index and to vectors produced by q.Model. Similarity is cosine similarity.
func (s *Store) SearchVector(ctx context.Context, q SearchQuery) ([]SearchRow, error) {
	args := []any{q.Lat, q.Lng, q.RadiusM, q.BuyerID, q.Vector, q.Model}
	price, args := priceFilter(args, q)
	args = append(args, q.Limit)
	rows, err := s.DB.QueryContext(ctx, `SELECT `+fmt.Sprintf(rowCols, searchPoint)+`, 1 - (l.embedding <=> $5::vector)
		FROM listings l JOIN sellers sl ON sl.id = l.seller_id
		WHERE `+liveFilter+` AND ST_DWithin(l.location, `+searchPoint+`, $3) AND sl.user_id <> $4
		  AND l.embedding IS NOT NULL AND l.embedding_model = $6`+price+`
		ORDER BY l.embedding <=> $5::vector, l.id LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, err
	}
	return scanSearchRows(rows)
}

// SearchText is the fallback when there are no vector results (or no embedding provider): trigram
// similarity on the title (tolerates typos), or any query word contained in the title or description.
// Similarity here is only the title's trigram score; the caller refines it with search.TextScore.
func (s *Store) SearchText(ctx context.Context, q SearchQuery) ([]SearchRow, error) {
	args := []any{q.Lat, q.Lng, q.RadiusM, q.BuyerID, q.Text}
	// The trigram score is computed once per row, in an inner query, and reused to filter and order.
	match := `t.sim > 0.1`
	if len(q.Tokens) > 0 {
		patterns := make([]string, len(q.Tokens))
		for i, tok := range q.Tokens {
			patterns[i] = "%" + tok + "%"
		}
		args = append(args, pq.Array(patterns))
		match += fmt.Sprintf(` OR lower(t.title || ' ' || t.description) LIKE ANY($%d::TEXT[])`, len(args))
	}
	price, args := priceFilter(args, q)
	args = append(args, q.Limit)
	rows, err := s.DB.QueryContext(ctx, `SELECT t.id, t.dist, t.published, t.category, t.subcategory, t.condition, t.title, t.description,
			t.price, t.shop_name, t.verified, t.sim
		FROM (SELECT l.id, ST_Distance(l.location, `+searchPoint+`) AS dist, COALESCE(l.published_at, l.created_at) AS published,
				l.category, l.subcategory, l.condition, l.title, l.description, l.display_price_cents AS price, sl.shop_name,
				sl.status = 'verified' AS verified, similarity(l.title, $5)::FLOAT8 AS sim
			FROM listings l JOIN sellers sl ON sl.id = l.seller_id
			WHERE `+liveFilter+` AND ST_DWithin(l.location, `+searchPoint+`, $3) AND sl.user_id <> $4`+price+`) t
		WHERE `+match+`
		ORDER BY t.sim DESC, t.id LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, err
	}
	return scanSearchRows(rows)
}

// SimilarListings returns live listings whose embedding is within maxDistance (cosine distance) of
// the given listing's and that lie within radiusM of it, nearest in meaning first (spec G4). A listing
// with no embedding yet has no similar items.
func (s *Store) SimilarListings(ctx context.Context, listingID, buyerID string, maxDistance float64, radiusM, limit int) ([]SearchRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+fmt.Sprintf(rowCols, `src.location`)+`, 1 - (l.embedding <=> src.embedding)
		FROM listings src, listings l JOIN sellers sl ON sl.id = l.seller_id
		WHERE src.id = $1 AND src.embedding IS NOT NULL AND l.id <> src.id AND `+liveFilter+`
		  AND l.embedding IS NOT NULL AND l.embedding_model = src.embedding_model
		  AND (l.embedding <=> src.embedding) < $2 AND ST_DWithin(l.location, src.location, $3) AND sl.user_id <> $4
		ORDER BY l.embedding <=> src.embedding, l.id LIMIT $5`, listingID, maxDistance, radiusM, buyerID, limit)
	if err != nil {
		return nil, err
	}
	return scanSearchRows(rows)
}

// AlsoViewed returns live listings near the given one that at least minBuyers distinct buyers
// showed interest in (swiped right or up) within a day of showing interest in it, most shared
// first. Interest is the available proxy for "viewed together" until interactions are recorded.
func (s *Store) AlsoViewed(ctx context.Context, listingID, buyerID string, radiusM, minBuyers, limit int) ([]SearchRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+fmt.Sprintf(rowCols, `src.location`)+`, co.buyers::FLOAT8
		FROM (SELECT w2.listing_id, count(DISTINCT w2.buyer_id) AS buyers
			FROM swipes w1 JOIN swipes w2 ON w2.buyer_id = w1.buyer_id AND w2.listing_id <> w1.listing_id
			WHERE w1.listing_id = $1 AND w1.action IN ('right', 'up') AND w2.action IN ('right', 'up')
			  AND w2.at BETWEEN w1.at - INTERVAL '24 hours' AND w1.at + INTERVAL '24 hours'
			GROUP BY w2.listing_id HAVING count(DISTINCT w2.buyer_id) >= $2) co
		JOIN listings l ON l.id = co.listing_id JOIN sellers sl ON sl.id = l.seller_id
		JOIN listings src ON src.id = $1
		WHERE `+liveFilter+` AND ST_DWithin(l.location, src.location, $3) AND sl.user_id <> $4
		ORDER BY co.buyers DESC, l.id LIMIT $5`, listingID, minBuyers, radiusM, buyerID, limit)
	if err != nil {
		return nil, err
	}
	return scanSearchRows(rows)
}

// EmbedJob is a listing whose vector is missing or stale. Text is exactly what gets embedded and what
// the stored md5 is computed over (spec G3: title + " " + description).
type EmbedJob struct{ ID, Text string }

// EmbeddingsDue returns published listings with no vector, a vector from another model, or a vector
// made from text that has since changed.
func (s *Store) EmbeddingsDue(ctx context.Context, model string, limit int) ([]EmbedJob, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, title || ' ' || description FROM listings
		WHERE status = 'published' AND (embedding IS NULL OR embedding_model IS DISTINCT FROM $1
			OR embedding_md5 IS DISTINCT FROM md5(title || ' ' || description))
		ORDER BY updated_at DESC, id LIMIT $2`, model, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EmbedJob
	for rows.Next() {
		var j EmbedJob
		if err := rows.Scan(&j.ID, &j.Text); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// SetEmbedding stores a vector only if the listing's text still hashes to md5hex, so an edit made
// while the vector was being computed can never leave a vector that describes the old text.
func (s *Store) SetEmbedding(ctx context.Context, id, vector, model, md5hex string) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE listings SET embedding = $2::vector, embedding_model = $3, embedding_md5 = $4
		WHERE id = $1 AND md5(title || ' ' || description) = $4`, id, vector, model, md5hex)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SearchHistoryItem is one distinct past query of a buyer.
type SearchHistoryItem struct {
	Query string    `json:"query"`
	At    time.Time `json:"at"`
}

// SearchHistory returns the buyer's most recent distinct queries (case-insensitive), newest first.
func (s *Store) SearchHistory(ctx context.Context, userID string, limit int) ([]SearchHistoryItem, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT min(query), max(at) AS last FROM search_log WHERE user_id = $1
		GROUP BY lower(query) ORDER BY last DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SearchHistoryItem{}
	for rows.Next() {
		var h SearchHistoryItem
		if err := rows.Scan(&h.Query, &h.At); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// PopularQueries returns queries that start with prefix, found results, and were made by at least
// minUsers different buyers in the last 90 days, most popular first. The user threshold keeps one
// person's private search from ever being suggested to another.
func (s *Store) PopularQueries(ctx context.Context, prefix string, minUsers, limit int) ([]string, error) {
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(prefix))
	rows, err := s.DB.QueryContext(ctx, `SELECT min(query) FROM search_log
		WHERE lower(query) LIKE $1 ESCAPE '\' AND result_count > 0 AND at > now() - INTERVAL '90 days'
		GROUP BY lower(query) HAVING count(DISTINCT user_id) >= $2
		ORDER BY count(DISTINCT user_id) DESC, lower(query) LIMIT $3`, esc+"%", minUsers, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var q string
		if err := rows.Scan(&q); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}
