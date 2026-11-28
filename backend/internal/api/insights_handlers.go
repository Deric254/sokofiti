package api

import (
	"encoding/csv"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/enrich"
	"github.com/dericbi/sokofiti/backend/internal/gap"
	"github.com/dericbi/sokofiti/backend/internal/gapkey"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// The insights routes are for the platform owner's dashboards: they answer only to INTERNAL_API_TOKEN
// (like the internal wallet routes). Corporate access with tiers and API keys is a later week.

// MinDeficitBuyers is the fewest different buyers who must have made a search before it is shown. A
// search is personal until several people make it; this is a floor, callers may only raise it.
const MinDeficitBuyers = 3

func validCategory(c string) bool {
	for _, cat := range enrich.Taxonomy {
		if cat.Name == c {
			return true
		}
	}
	return false
}

// intParam reads an optional integer query parameter within [lo, hi].
func intParam(w http.ResponseWriter, r *http.Request, name string, def, lo, hi int) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		badRequest(w, name+" must be between "+strconv.Itoa(lo)+" and "+strconv.Itoa(hi))
		return 0, false
	}
	return n, true
}

// cellParams reads and validates the area, category and price bracket filters shared by the gap routes.
func cellParams(w http.ResponseWriter, r *http.Request) (area, category, bracket string, ok bool) {
	q := r.URL.Query()
	area, category, bracket = q.Get("area"), q.Get("category"), q.Get("price_bracket")
	switch {
	case area != "" && !gapkey.ValidArea(area):
		badRequest(w, "area must look like -26:736")
	case category != "" && !validCategory(category):
		badRequest(w, "unknown category")
	case bracket != "" && !gapkey.ValidBracket(bracket):
		badRequest(w, "price_bracket must be any, lt_1k, 1k_5k, 5k_20k, 20k_100k or gte_100k")
	default:
		return area, category, bracket, true
	}
	return "", "", "", false
}

func areaCenter(area string) map[string]any {
	lat, lng, _ := gapkey.AreaCenter(area)
	return map[string]any{"lat": math.Round(lat*1000) / 1000, "lng": math.Round(lng*1000) / 1000}
}

func gapView(g store.GapSnapshot) map[string]any {
	return map[string]any{"area": g.Area, "center": areaCenter(g.Area), "category": g.Category, "price_bracket": g.Bracket,
		"searches": g.Searches, "swipes": g.Swipes, "intents": g.Intents, "supply": g.Supply, "demand": g.Demand,
		"gap": g.Demand - g.Supply, "gap_index": g.GapIndex, "trend": g.Trend,
		"recommendation": gap.Recommendation(g.Category, g.Bracket, g.Demand, g.Supply)}
}

// GET /v1/insights/gaps?area=&category=&price_bracket=&min_gap_index=&min_demand=&limit= — the latest
// computation, biggest gap first.
func (s *Server) insightsGaps(w http.ResponseWriter, r *http.Request) {
	area, category, bracket, ok := cellParams(w, r)
	if !ok {
		return
	}
	f := store.GapFilter{Area: area, Category: category, Bracket: bracket}
	var okInt bool
	if f.MinDemand, okInt = intParam(w, r, "min_demand", 0, 0, 1_000_000); !okInt {
		return
	}
	if f.Limit, okInt = intParam(w, r, "limit", 100, 1, 500); !okInt {
		return
	}
	if v := r.URL.Query().Get("min_gap_index"); v != "" {
		x, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(x) || x < -1000 || x > 1 {
			badRequest(w, "min_gap_index must be a number up to 1")
			return
		}
		f.MinGapIndex = &x
	}
	rows, err := s.Store.LatestGaps(r.Context(), f)
	if err != nil {
		s.Log.Error("insights gaps", "err", err)
		internalErr(w)
		return
	}
	views := make([]map[string]any, len(rows))
	for i, g := range rows {
		views[i] = gapView(g)
	}
	resp := map[string]any{"gaps": views}
	if len(rows) > 0 {
		resp["computed_at"] = rows[0].ComputedAt
	}
	writeJSON(w, http.StatusOK, resp)
}

// GET /v1/insights/gaps/history?area=&category=&price_bracket=any&days=7 — one cell over time.
func (s *Server) insightsGapHistory(w http.ResponseWriter, r *http.Request) {
	area, category, bracket, ok := cellParams(w, r)
	if !ok {
		return
	}
	if area == "" || category == "" {
		badRequest(w, "area and category are required")
		return
	}
	if bracket == "" {
		bracket = gapkey.Any
	}
	days, ok := intParam(w, r, "days", 7, 1, 90)
	if !ok {
		return
	}
	rows, err := s.Store.GapHistory(r.Context(), store.GapKey{Area: area, Category: category, Bracket: bracket}, s.Now().AddDate(0, 0, -days))
	if err != nil {
		s.Log.Error("insights history", "err", err)
		internalErr(w)
		return
	}
	points := make([]map[string]any, len(rows))
	for i, g := range rows {
		points[i] = map[string]any{"at": g.ComputedAt, "searches": g.Searches, "swipes": g.Swipes, "intents": g.Intents, "supply": g.Supply,
			"demand": g.Demand, "gap_index": g.GapIndex, "trend": g.Trend}
	}
	writeJSON(w, http.StatusOK, map[string]any{"area": area, "category": category, "price_bracket": bracket, "points": points})
}

// GET /v1/insights/alerts?status=open|resolved&limit= — the gap alerts (the dashboard notifications).
func (s *Server) insightsAlerts(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status != "" && status != "open" && status != "resolved" {
		badRequest(w, "status must be open or resolved")
		return
	}
	limit, ok := intParam(w, r, "limit", 50, 1, 200)
	if !ok {
		return
	}
	alerts, err := s.Store.GapAlerts(r.Context(), status, limit)
	if err != nil {
		s.Log.Error("insights alerts", "err", err)
		internalErr(w)
		return
	}
	views := make([]map[string]any, len(alerts))
	for i, a := range alerts {
		views[i] = map[string]any{"id": a.ID, "status": a.Status, "area": a.Area, "center": areaCenter(a.Area), "category": a.Category,
			"price_bracket": a.PriceBracket, "demand": a.Demand, "supply": a.Supply, "gap": a.Demand - a.Supply, "gap_index": a.GapIndex,
			"trend": a.Trend, "recommendation": a.Recommendation, "opened_at": a.OpenedAt, "updated_at": a.UpdatedAt, "resolved_at": a.ResolvedAt}
	}
	writeJSON(w, http.StatusOK, map[string]any{"alerts": views})
}

// GET /v1/insights/deficit?days=7&area=&min_users=3&limit=100&format=json|csv — the searches that found
// nothing, by area: what buyers want that no listing offers.
func (s *Server) insightsDeficit(w http.ResponseWriter, r *http.Request) {
	area := r.URL.Query().Get("area")
	if area != "" && !gapkey.ValidArea(area) {
		badRequest(w, "area must look like -26:736")
		return
	}
	days, ok := intParam(w, r, "days", 7, 1, 90)
	if !ok {
		return
	}
	minUsers, ok := intParam(w, r, "min_users", MinDeficitBuyers, MinDeficitBuyers, 1_000_000)
	if !ok {
		return
	}
	limit, ok := intParam(w, r, "limit", 100, 1, 1000)
	if !ok {
		return
	}
	format := r.URL.Query().Get("format")
	if format != "" && format != "json" && format != "csv" {
		badRequest(w, "format must be json or csv")
		return
	}
	rows, err := s.Store.DeficitQueries(r.Context(), s.Now().AddDate(0, 0, -days), area, minUsers, limit)
	if err != nil {
		s.Log.Error("insights deficit", "err", err)
		internalErr(w)
		return
	}
	if format == "csv" {
		writeDeficitCSV(w, rows, s.Now())
		return
	}
	views := make([]map[string]any, len(rows))
	for i, d := range rows {
		v := map[string]any{"query": d.Query, "count": d.Count, "buyers": d.Users, "last_seen": d.LastSeen}
		if d.Area != "" {
			v["area"], v["center"] = d.Area, areaCenter(d.Area)
		}
		if d.Category != "" {
			v["suggested_category"] = d.Category
		}
		views[i] = v
	}
	writeJSON(w, http.StatusOK, map[string]any{"deficit": views})
}

// csvSafe stops a spreadsheet from running a cell as a formula. Search text is typed by strangers, and a
// cell beginning with = + - @ (or a tab or carriage return) is a formula in Excel and Sheets.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func writeDeficitCSV(w http.ResponseWriter, rows []store.DeficitQuery, now time.Time) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="deficit-`+now.UTC().Format("2006-01-02")+`.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"query", "area", "area_lat", "area_lng", "count", "buyers", "last_seen", "suggested_category"})
	for _, d := range rows {
		lat, lng := "", ""
		if la, ln, ok := gapkey.AreaCenter(d.Area); ok {
			lat, lng = strconv.FormatFloat(math.Round(la*1000)/1000, 'f', 3, 64), strconv.FormatFloat(math.Round(ln*1000)/1000, 'f', 3, 64)
		}
		_ = cw.Write([]string{csvSafe(d.Query), d.Area, lat, lng, strconv.Itoa(d.Count), strconv.Itoa(d.Users), d.LastSeen.UTC().Format(time.RFC3339), d.Category})
	}
	cw.Flush()
}
