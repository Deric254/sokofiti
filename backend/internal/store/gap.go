package store

import (
	"context"
	"strconv"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/gapkey"
)

// GapCount is how many searches, swipes or listings fall in one (area, category, price bracket). Bracket
// is empty when the thing has no price (a search that named no budget).
type GapCount struct {
	Area, Category, Bracket string
	N                       int
}

// GapRow is one computed (area, category, bracket) cell of the supply-demand gap.
type GapRow struct {
	Area, Category, Bracket string
	Searches, Swipes        int
	Intents                 int
	Supply, Demand          int
	GapIndex                float64
	Trend                   string
}

func (s *Store) gapCounts(ctx context.Context, q string, args ...any) ([]GapCount, error) {
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GapCount
	for rows.Next() {
		var c GapCount
		if err := rows.Scan(&c.Area, &c.Category, &c.Bracket, &c.N); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GapSearches counts searches since the cutoff that can be placed: those with a location (a ~1 km cell,
// recorded only for buyers who granted analytics consent) and a category the parser recognised.
func (s *Store) GapSearches(ctx context.Context, since time.Time) ([]GapCount, error) {
	return s.gapCounts(ctx, `SELECT `+gapkey.AreaSQL(`split_part(cell, ',', 1)`, `split_part(cell, ',', 2)`)+`,
			parsed->>'category', COALESCE(`+gapkey.BracketSQL(`COALESCE((parsed->>'price_max')::NUMERIC, (parsed->>'price_min')::NUMERIC)`)+`, ''), count(*)
		FROM search_log WHERE at > $1 AND cell IS NOT NULL AND parsed->>'category' IS NOT NULL GROUP BY 1, 2, 3`, since)
}

// GapSwipes counts "interested" swipes (right or up) since the cutoff, placed where the listing is: the
// buyer's own position is not needed, so every buyer's swipe counts.
func (s *Store) GapSwipes(ctx context.Context, since time.Time) ([]GapCount, error) {
	return s.gapCounts(ctx, `SELECT `+gapkey.AreaSQL(`ST_Y(l.location::GEOMETRY)`, `ST_X(l.location::GEOMETRY)`)+`,
			l.category, `+gapkey.BracketSQL(`l.display_price_cents / 100.0`)+`, count(*)
		FROM swipes s JOIN listings l ON l.id = s.listing_id
		WHERE s.at > $1 AND s.action IN ('right', 'up') AND l.location IS NOT NULL GROUP BY 1, 2, 3`, since)
}

// GapSupply counts listings buyers can see right now.
func (s *Store) GapSupply(ctx context.Context) ([]GapCount, error) {
	return s.gapCounts(ctx, `SELECT `+gapkey.AreaSQL(`ST_Y(l.location::GEOMETRY)`, `ST_X(l.location::GEOMETRY)`)+`,
			l.category, `+gapkey.BracketSQL(`l.display_price_cents / 100.0`)+`, count(*)
		FROM listings l WHERE l.status = 'published' AND (l.expires_at IS NULL OR l.expires_at > now()) AND l.location IS NOT NULL GROUP BY 1, 2, 3`)
}

// GapKey identifies one cell.
type GapKey struct{ Area, Category, Bracket string }

// PreviousGapIndexes returns each cell's most recent gap index recorded between oldest and newest, to see
// which way it is moving.
func (s *Store) PreviousGapIndexes(ctx context.Context, oldest, newest time.Time) (map[GapKey]float64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT ON (area, category, price_bracket) area, category, price_bracket, gap_index
		FROM gap_snapshots WHERE computed_at >= $1 AND computed_at <= $2
		ORDER BY area, category, price_bracket, computed_at DESC`, oldest, newest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[GapKey]float64{}
	for rows.Next() {
		var k GapKey
		var v float64
		if err := rows.Scan(&k.Area, &k.Category, &k.Bracket, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// OpenGapAlert is an alert that has not been resolved.
type OpenGapAlert struct {
	ID        string
	Key       GapKey
	UpdatedAt time.Time
}

func (s *Store) OpenGapAlerts(ctx context.Context) ([]OpenGapAlert, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, area, category, price_bracket, updated_at FROM gap_alerts WHERE status = 'open'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenGapAlert
	for rows.Next() {
		var a OpenGapAlert
		if err := rows.Scan(&a.ID, &a.Key.Area, &a.Key.Category, &a.Key.Bracket, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SaveGapSnapshot records the rows computed at one instant and forgets snapshots older than keepAfter, in
// one transaction. Saving the same instant twice changes nothing.
func (s *Store) SaveGapSnapshot(ctx context.Context, at time.Time, rows []GapRow, keepAfter time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO gap_snapshots (computed_at, area, category, price_bracket, searches, swipes, intents, supply, demand, gap_index, trend)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, at, r.Area, r.Category, r.Bracket, r.Searches, r.Swipes, r.Intents, r.Supply, r.Demand, r.GapIndex, r.Trend); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gap_snapshots WHERE computed_at < $1`, keepAfter); err != nil {
		return err
	}
	return tx.Commit()
}

// GapSnapshot is a stored row with the time it was computed.
type GapSnapshot struct {
	ComputedAt time.Time
	GapRow
}

// GapFilter narrows the latest snapshot. Zero values mean "any".
type GapFilter struct {
	Area, Category, Bracket string
	MinGapIndex             *float64
	MinDemand               int
	Limit                   int
}

// LatestGaps returns the most recent snapshot's rows, biggest gap first.
func (s *Store) LatestGaps(ctx context.Context, f GapFilter) ([]GapSnapshot, error) {
	q := `SELECT computed_at, area, category, price_bracket, searches, swipes, intents, supply, demand, gap_index, trend
		FROM gap_snapshots WHERE computed_at = (SELECT max(computed_at) FROM gap_snapshots) AND demand >= $1`
	args := []any{f.MinDemand}
	add := func(cond string, v any) {
		args = append(args, v)
		q += ` AND ` + cond + strconv.Itoa(len(args))
	}
	if f.Area != "" {
		add("area = $", f.Area)
	}
	if f.Category != "" {
		add("category = $", f.Category)
	}
	if f.Bracket != "" {
		add("price_bracket = $", f.Bracket)
	}
	if f.MinGapIndex != nil {
		add("gap_index >= $", *f.MinGapIndex)
	}
	args = append(args, f.Limit)
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY gap_index DESC, demand DESC, area, category, price_bracket LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GapSnapshot{}
	for rows.Next() {
		var g GapSnapshot
		if err := rows.Scan(&g.ComputedAt, &g.Area, &g.Category, &g.Bracket, &g.Searches, &g.Swipes, &g.Intents, &g.Supply, &g.Demand, &g.GapIndex, &g.Trend); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GapHistory returns one cell's snapshots since the cutoff, oldest first.
func (s *Store) GapHistory(ctx context.Context, k GapKey, since time.Time) ([]GapSnapshot, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT computed_at, area, category, price_bracket, searches, swipes, intents, supply, demand, gap_index, trend
		FROM gap_snapshots WHERE area = $1 AND category = $2 AND price_bracket = $3 AND computed_at >= $4 ORDER BY computed_at`, k.Area, k.Category, k.Bracket, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GapSnapshot{}
	for rows.Next() {
		var g GapSnapshot
		if err := rows.Scan(&g.ComputedAt, &g.Area, &g.Category, &g.Bracket, &g.Searches, &g.Swipes, &g.Intents, &g.Supply, &g.Demand, &g.GapIndex, &g.Trend); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GapAlert is an alert as the dashboard shows it.
type GapAlert struct {
	ID             string     `json:"id"`
	Area           string     `json:"area"`
	Category       string     `json:"category"`
	PriceBracket   string     `json:"price_bracket"`
	Status         string     `json:"status"`
	Demand         int        `json:"demand"`
	Supply         int        `json:"supply"`
	GapIndex       float64    `json:"gap_index"`
	Trend          string     `json:"trend"`
	Recommendation string     `json:"recommendation"`
	OpenedAt       time.Time  `json:"opened_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
}

func (s *Store) GapAlerts(ctx context.Context, status string, limit int) ([]GapAlert, error) {
	q, args := `SELECT id, area, category, price_bracket, status, demand, supply, gap_index, trend, recommendation, opened_at, updated_at, resolved_at FROM gap_alerts`, []any{}
	if status != "" {
		args = append(args, status)
		q += ` WHERE status = $1`
	}
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY updated_at DESC, id LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GapAlert{}
	for rows.Next() {
		var a GapAlert
		if err := rows.Scan(&a.ID, &a.Area, &a.Category, &a.PriceBracket, &a.Status, &a.Demand, &a.Supply, &a.GapIndex, &a.Trend, &a.Recommendation, &a.OpenedAt, &a.UpdatedAt, &a.ResolvedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeficitQuery is a search that found nothing, seen at least minUsers different buyers' worth of times.
type DeficitQuery struct {
	Query    string
	Area     string // empty when the searches carried no location
	Count    int
	Users    int
	LastSeen time.Time
	Category string // the category the parser most often assigned, if any
}

// DeficitQueries lists the searches that returned nothing since the cutoff, grouped by the query text
// (case-insensitive) and area, most frequent first. A query appears only if at least minUsers different
// buyers made it: one person's private search must never be shown as "demand". A non-empty area keeps
// only searches made in that area.
func (s *Store) DeficitQueries(ctx context.Context, since time.Time, area string, minUsers, limit int) ([]DeficitQuery, error) {
	rows, err := s.DB.QueryContext(ctx, `WITH base AS (
			SELECT lower(query) AS q, CASE WHEN cell IS NULL THEN NULL ELSE `+gapkey.AreaSQL(`split_part(cell, ',', 1)`, `split_part(cell, ',', 2)`)+` END AS area,
				parsed->>'category' AS cat, user_id, at
			FROM search_log WHERE result_count = 0 AND at > $1),
		agg AS (SELECT q, area, count(*) AS n, count(DISTINCT user_id) AS users, max(at) AS last_seen FROM base WHERE ($4 = '' OR area = $4)
			GROUP BY q, area HAVING count(DISTINCT user_id) >= $2),
		cats AS (SELECT DISTINCT ON (q, area) q, area, cat FROM (SELECT q, area, cat, count(*) AS c FROM base WHERE cat IS NOT NULL GROUP BY q, area, cat) x
			ORDER BY q, area, c DESC, cat)
		SELECT a.q, COALESCE(a.area, ''), a.n, a.users, a.last_seen, COALESCE(c.cat, '')
		FROM agg a LEFT JOIN cats c ON c.q = a.q AND c.area IS NOT DISTINCT FROM a.area
		ORDER BY a.n DESC, a.last_seen DESC, a.q LIMIT $3`, since, minUsers, limit, area)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeficitQuery{}
	for rows.Next() {
		var d DeficitQuery
		if err := rows.Scan(&d.Query, &d.Area, &d.Count, &d.Users, &d.LastSeen, &d.Category); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
