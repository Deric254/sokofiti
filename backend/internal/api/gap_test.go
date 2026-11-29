package api_test

import (
	"errors"

	"context"
	"encoding/json"
	"fmt"
	emitpkg "github.com/dericbi/sokofiti/backend/internal/emit"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/gap"
	"github.com/dericbi/sokofiti/backend/internal/gapkey"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// gapScope limits the engine to the given areas: the test database also holds the demand and supply that
// other tests left behind, and the real job rightly counts all of it.
type gapScope struct {
	*store.Store
	areas map[string]bool
}

func (g gapScope) counts(c []store.GapCount, err error) ([]store.GapCount, error) {
	var out []store.GapCount
	for _, x := range c {
		if g.areas[x.Area] {
			out = append(out, x)
		}
	}
	return out, err
}

func (g gapScope) GapSearches(ctx context.Context, since time.Time) ([]store.GapCount, error) {
	return g.counts(g.Store.GapSearches(ctx, since))
}
func (g gapScope) GapSwipes(ctx context.Context, since time.Time) ([]store.GapCount, error) {
	return g.counts(g.Store.GapSwipes(ctx, since))
}
func (g gapScope) GapSupply(ctx context.Context) ([]store.GapCount, error) {
	return g.counts(g.Store.GapSupply(ctx))
}
func (g gapScope) OpenGapAlerts(ctx context.Context) ([]store.OpenGapAlert, error) {
	all, err := g.Store.OpenGapAlerts(ctx)
	var out []store.OpenGapAlert
	for _, a := range all {
		if g.areas[a.Key.Area] {
			out = append(out, a)
		}
	}
	return out, err
}
func (g gapScope) PreviousGapIndexes(ctx context.Context, o, n time.Time) (map[store.GapKey]float64, error) {
	all, err := g.Store.PreviousGapIndexes(ctx, o, n)
	out := map[store.GapKey]float64{}
	for k, v := range all {
		if g.areas[k.Area] {
			out[k] = v
		}
	}
	return out, err
}

func (h *harness) gapJob(areas ...string) *gap.Service {
	set := map[string]bool{}
	for _, a := range areas {
		set[a] = true
	}
	return &gap.Service{State: gapScope{h.st, set}, Emitter: h.srv.Emitter, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: time.Now,
		Claim: func(context.Context, string, time.Duration) (bool, error) { return true, nil },
		Cfg:   gap.Config{AlertIndex: 0.7, AlertDemand: 10, MinDemandStored: 5, Window: 7 * 24 * time.Hour, Retention: 90 * 24 * time.Hour}}
}

// areaOf asks the database which area a listing is in: the same arithmetic the engine uses.
func (h *harness) areaOf(listing string) string {
	h.t.Helper()
	var a string
	if err := h.st.DB.QueryRow(`SELECT `+gapkey.AreaSQL(`ST_Y(location::GEOMETRY)`, `ST_X(location::GEOMETRY)`)+` FROM listings WHERE id = $1`, listing).Scan(&a); err != nil {
		h.t.Fatal(err)
	}
	return a
}

func cellOf(p place) string { return fmt.Sprintf("%.2f,%.2f", p.lat, p.lng) }

// seedSearches logs n searches. cell "" means the buyer had not granted analytics consent.
func (h *harness) seedSearches(n int, query, parsed string, results int, cell string, age time.Duration, users ...string) {
	h.t.Helper()
	for i := 0; i < n; i++ {
		user := event.NewUUID()
		if len(users) > 0 {
			user = users[i%len(users)]
		}
		var c any
		if cell != "" {
			c = cell
		}
		if _, err := h.st.DB.Exec(`INSERT INTO search_log (id, user_id, query, parsed, result_count, source, latency_ms, cell, at)
			VALUES ($1, $2, $3, $4::JSONB, $5, 'vector', 5, $6, now() - $7::INTERVAL)`, event.NewUUID(), user, query, parsed, results, c, fmt.Sprintf("%d seconds", int(age.Seconds()))); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *harness) seedSwipes(listing, action string, n int, age time.Duration) {
	h.t.Helper()
	for i := 0; i < n; i++ {
		if _, err := h.st.DB.Exec(`INSERT INTO swipes (buyer_id, listing_id, action, at) VALUES ($1, $2, $3, now() - $4::INTERVAL)`,
			event.NewUUID(), listing, action, fmt.Sprintf("%d seconds", int(age.Seconds()))); err != nil {
			h.t.Fatal(err)
		}
	}
}

func rowOf(rows []store.GapRow, cat, bracket string) *store.GapRow {
	for i := range rows {
		if rows[i].Category == cat && rows[i].Bracket == bracket {
			return &rows[i]
		}
	}
	return nil
}

// A market with real demand: three TVs for sale and a lot of people wanting one.
type market struct {
	base     place
	area     string
	listings []string
	seller   string
}

func (h *harness) market() market {
	m := market{base: randomBase()}
	for i := 0; i < 3; i++ {
		_, id := h.live(m.base, fmt.Sprint("Samsung TV ", i), nil)
		m.listings = append(m.listings, id)
	}
	m.area = h.areaOf(m.listings[0])
	return m
}

const week = 7 * 24 * time.Hour

func (h *harness) crowd(m market) {
	cell := cellOf(m.base)
	h.seedSearches(6, "tv", `{"category":"Electronics","price_max":50000}`, 1, cell, time.Hour)
	h.seedSearches(4, "any tv", `{"category":"Electronics"}`, 1, cell, time.Hour)
	h.seedSearches(1, "sofa", `{"category":"Home"}`, 1, cell, time.Hour)
	h.seedSearches(3, "tv no consent", `{"category":"Electronics"}`, 1, "", time.Hour)    // no location: cannot be placed
	h.seedSearches(2, "something", `{}`, 1, cell, time.Hour)                              // no category recognised
	h.seedSearches(5, "old tv", `{"category":"Electronics"}`, 1, cell, week+24*time.Hour) // outside the window
	h.seedSwipes(m.listings[0], "right", 5, time.Hour)
	h.seedSwipes(m.listings[1], "up", 2, time.Hour)
	h.seedSwipes(m.listings[0], "left", 4, time.Hour)          // not interest
	h.seedSwipes(m.listings[2], "right", 3, week+24*time.Hour) // outside the window
}

func TestGapCountsWhatBuyersWantAndWhatSellersOffer(t *testing.T) {
	h := newHarness(t)
	m := h.market()
	h.crowd(m)
	// listings that are not for sale do not count as supply
	if _, err := h.st.DB.Exec(`UPDATE listings SET status = 'sold' WHERE id = $1`, h.liveFor(h.sellerAt(m.base), m.base, "Sold TV", nil)); err != nil {
		t.Fatal(err)
	}
	h.draftAt(h.sellerAt(m.base), m.base)
	expired := h.liveFor(h.sellerAt(m.base), m.base, "Expired TV", nil)
	if _, err := h.st.DB.Exec(`UPDATE listings SET expires_at = now() - INTERVAL '1 day' WHERE id = $1`, expired); err != nil {
		t.Fatal(err)
	}

	rows, err := h.gapJob(m.area).Compute(context.Background(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	any := rowOf(rows, "Electronics", "any")
	if any == nil || any.Searches != 10 || any.Swipes != 7 || any.Demand != 17 || any.Supply != 3 || any.GapIndex != 0.8235 {
		t.Fatalf("Electronics, any price: %+v", any)
	}
	mid := rowOf(rows, "Electronics", "20k_100k")
	if mid == nil || mid.Searches != 6 || mid.Swipes != 7 || mid.Demand != 13 || mid.Supply != 3 || mid.GapIndex != 0.7692 {
		t.Fatalf("Electronics, KES 20-100k (a TV is KES 38,500; six searches named a budget of 50,000): %+v", mid)
	}
	if home := rowOf(rows, "Home", "any"); home == nil || home.Demand != 1 || home.Supply != 0 || home.GapIndex != 1 {
		t.Fatalf("%+v", home)
	}
	for _, r := range rows {
		if r.Area != m.area {
			t.Fatalf("a row outside the area: %+v", r)
		}
		if r.Bracket != "any" && r.Bracket != "20k_100k" {
			t.Fatalf("no listing or budget in bracket %s: %+v", r.Bracket, r)
		}
	}
}

func TestSQLAndGoAgreeOnAreasAndBrackets(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct{ lat, lng float64 }{{-1.28, 36.82}, {0, 0}, {0.05, 0.05}, {0.04, 0.04}, {-0.05, -0.05}, {-0.06, -0.01}, {-4.05, 39.67}, {12.34, -5.67}, {0.2, 0.15}} {
		var got string
		if err := h.st.DB.QueryRow(`SELECT `+gapkey.AreaSQL(`$1::NUMERIC`, `$2::NUMERIC`), c.lat, c.lng).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := gapkey.AreaOf(c.lat, c.lng); got != want {
			t.Errorf("(%v, %v): SQL %s, Go %s", c.lat, c.lng, got, want)
		}
	}
	for _, kes := range []float64{0, 999.99, 1000, 4999.99, 5000, 19999.99, 20000, 99999.99, 100000, 2e6} {
		var got string
		if err := h.st.DB.QueryRow(`SELECT `+gapkey.BracketSQL(`$1::NUMERIC`), kes).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := gapkey.BracketOfKES(kes); got != want {
			t.Errorf("KES %v: SQL %s, Go %s", kes, got, want)
		}
	}
	var null *string
	if err := h.st.DB.QueryRow(`SELECT ` + gapkey.BracketSQL(`NULL::NUMERIC`)).Scan(&null); err != nil || null != nil {
		t.Fatalf("no price, no bracket: %v %v", null, err)
	}
}

func (h *harness) alerts(area, status string) int {
	h.t.Helper()
	var n int
	if err := h.st.DB.QueryRow(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = $2`, area, status).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestAlertsOpenRefreshResolveAndReopenAsNewOnes(t *testing.T) {
	h := newHarness(t)
	m := h.market()
	h.crowd(m)
	job := h.gapJob(m.area)

	res, err := job.RunOnce(context.Background())
	if err != nil || res.Opened != 2 || res.Refreshed != 0 || res.Resolved != 0 || res.Stored != 2 {
		t.Fatalf("two cells fire (any price and KES 20-100k); the Home cell has too little demand to store: %+v %v", res, err)
	}
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'open'`, []any{m.area}, 2)
	var rec string
	var demand, supply int
	var trend string
	if err := h.st.DB.QueryRow(`SELECT recommendation, demand, supply, trend FROM gap_alerts WHERE area = $1 AND price_bracket = 'any' AND category = 'Electronics'`, m.area).Scan(&rec, &demand, &supply, &trend); err != nil {
		t.Fatal(err)
	}
	if demand != 17 || supply != 3 || trend != "stable" || !strings.Contains(rec, "17 buyers") || !strings.Contains(rec, "only 3 listings") {
		t.Fatalf("%q %d %d %s", rec, demand, supply, trend)
	}

	// the same hour again: nothing to say, nothing emitted
	if res, _ = job.RunOnce(context.Background()); res.Opened != 0 || res.Refreshed != 0 || res.Resolved != 0 {
		t.Fatalf("%+v", res)
	}
	// an hour later the open alerts' figures are refreshed in place (no duplicates)
	if _, err := h.st.DB.Exec(`UPDATE gap_alerts SET updated_at = now() - INTERVAL '2 hours' WHERE area = $1`, m.area); err != nil {
		t.Fatal(err)
	}
	if res, _ = job.RunOnce(context.Background()); res.Refreshed != 2 || res.Opened != 0 {
		t.Fatalf("%+v", res)
	}
	time.Sleep(300 * time.Millisecond)
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'open' AND updated_at > now() - INTERVAL '1 minute'`, []any{m.area}, 2)

	// supply catches up: the gap closes and the alerts resolve
	var extra []string
	for i := 0; i < 4; i++ {
		_, id := h.live(m.base, "Another TV", nil)
		extra = append(extra, id)
	}
	if res, _ = job.RunOnce(context.Background()); res.Resolved != 2 {
		t.Fatalf("%+v", res)
	}
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'resolved' AND resolved_at IS NOT NULL`, []any{m.area}, 2)
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'open'`, []any{m.area}, 0)

	// the gap returns: a new alert, never the old one reopened
	for _, id := range extra {
		if _, err := h.st.DB.Exec(`UPDATE listings SET status = 'sold' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	if res, _ = job.RunOnce(context.Background()); res.Opened != 2 {
		t.Fatalf("%+v", res)
	}
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'open'`, []any{m.area}, 2)
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'resolved'`, []any{m.area}, 2)
}

func TestTheDatabaseNeverHoldsTwoOpenAlertsForOneCell(t *testing.T) {
	h := newHarness(t)
	m := h.market()
	emit := func(id string) error {
		t.Helper()
		eid, err := h.srv.Emitter.Emit(context.Background(), "gap.alert_triggered", event.Actor{ID: "00000000-0000-4000-8000-000000000001", Role: "system"}, event.Subject{ID: id, Type: "gap_alert"},
			map[string]any{"alert_id": id, "area": m.area, "category": "Electronics", "price_bracket": "any", "demand": 60, "supply": 1, "gap_index": 0.98, "trend": "stable", "recommendation": "x"})
		if err != nil {
			return err
		}
		h.st.WaitApplied(context.Background(), eid, 3*time.Second)
		return nil
	}
	if err := emit(event.NewUUID()); err != nil {
		t.Fatal(err)
	}
	// a second alert for the same cell is refused by the database, and now the caller is told at once
	if err := emit(event.NewUUID()); !errors.Is(err, emitpkg.ErrRejected) {
		t.Fatalf("a second open alert for one cell must be rejected, got %v", err)
	}
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'open'`, []any{m.area}, 1)
}

func TestSnapshotsRecordTrendAndAreForgottenAfterRetention(t *testing.T) {
	h := newHarness(t)
	m := h.market()
	h.crowd(m)
	job := h.gapJob(m.area)
	old := func(computedAt string, index float64) {
		t.Helper()
		if _, err := h.st.DB.Exec(`INSERT INTO gap_snapshots (computed_at, area, category, price_bracket, searches, swipes, intents, supply, demand, gap_index, trend)
			VALUES (now() - $1::INTERVAL, $2, 'Electronics', 'any', 1, 1, 0, 1, 2, $3, 'stable')`, computedAt, m.area, index); err != nil {
			t.Fatal(err)
		}
	}
	old("5 hours", 0.4)  // it was 0.4, now 0.82: increasing
	old("100 days", 0.5) // far past retention
	if _, err := job.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	var trend string
	if err := h.st.DB.QueryRow(`SELECT trend FROM gap_snapshots WHERE area = $1 AND category = 'Electronics' AND price_bracket = 'any' AND computed_at > now() - INTERVAL '1 minute'`, m.area).Scan(&trend); err != nil || trend != "increasing" {
		t.Fatalf("%q %v", trend, err)
	}
	h.awaitCount(`SELECT count(*) FROM gap_snapshots WHERE area = $1 AND computed_at < now() - INTERVAL '90 days'`, []any{m.area}, 0)
	h.awaitCount(`SELECT count(*) FROM gap_snapshots WHERE area = $1 AND computed_at < now() - INTERVAL '1 hour'`, []any{m.area}, 1) // the 5 hour old one is kept
	// cells below the storage threshold are not recorded
	h.awaitCount(`SELECT count(*) FROM gap_snapshots WHERE area = $1 AND category = 'Home'`, []any{m.area}, 0)
	// running it again later gives the cell a second point to compare with
	if _, err := job.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.awaitCount(`SELECT count(*) FROM gap_snapshots WHERE area = $1 AND category = 'Electronics' AND price_bracket = 'any' AND computed_at > now() - INTERVAL '1 minute'`, []any{m.area}, 2)
}

func TestOnlyOneReplicaComputesAWindow(t *testing.T) {
	h := newHarness(t)
	m := h.market()
	h.crowd(m)
	claimed := map[string]bool{}
	claim := func(_ context.Context, k string, _ time.Duration) (bool, error) {
		if claimed[k] {
			return false, nil
		}
		claimed[k] = true
		return true, nil
	}
	a, b := h.gapJob(m.area), h.gapJob(m.area)
	a.Claim, b.Claim = claim, claim
	// Start of a 15 minute window, so fixed and fixed+1m are always in the same window. With time.Now() the
	// second replica landed in the next window one minute in fifteen, claimed it too and the test failed at random.
	fixed := time.Now().UTC().Truncate(15 * time.Minute)
	a.Now, b.Now = func() time.Time { return fixed }, func() time.Time { return fixed.Add(time.Minute) }
	r1, _ := a.RunOnce(context.Background())
	r2, _ := b.RunOnce(context.Background())
	if r1.Skipped || !r2.Skipped {
		t.Fatalf("%+v %+v", r1, r2)
	}
}

func (h *harness) getInternal(path, token string) (resp, string) {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.api.URL+path, nil)
	req.Header.Set("X-Test-IP", "ip-"+event.NewUUID())
	if token != "" {
		req.Header.Set("X-Internal-Token", token)
	}
	r, err := h.api.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	out := resp{Status: r.StatusCode, Header: r.Header}
	_ = json.Unmarshal(raw, &out.Body)
	return out, string(raw)
}

func TestInsightsRoutesNeedTheInternalToken(t *testing.T) {
	h := newHarness(t)
	h.srv.InternalToken = internalToken
	for _, p := range []string{"/v1/insights/gaps", "/v1/insights/gaps/history?area=1:1&category=Home", "/v1/insights/alerts", "/v1/insights/deficit"} {
		if r, _ := h.getInternal(p, ""); r.Status != 404 {
			t.Errorf("%s without a token: %d", p, r.Status)
		}
		if r, _ := h.getInternal(p, "wrong"); r.Status != 404 {
			t.Errorf("%s with a wrong token: %d", p, r.Status)
		}
	}
	h.wantStatus(h.do("GET", "/v1/insights/gaps", h.signupAccess(), nil), 404, "a signed-in user is not the owner")
	h.srv.InternalToken = ""
	if r, _ := h.getInternal("/v1/insights/gaps", internalToken); r.Status != 404 {
		t.Fatal("the routes must not exist when no token is configured")
	}
}

func TestInsightsExposeTheLatestGapsHistoryAndAlerts(t *testing.T) {
	h := newHarness(t)
	h.srv.InternalToken = internalToken
	m := h.market()
	h.crowd(m)
	job := h.gapJob(m.area)
	for i := 0; i < 2; i++ {
		if _, err := job.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.awaitCount(`SELECT count(*) FROM gap_alerts WHERE area = $1 AND status = 'open'`, []any{m.area}, 2)

	r, _ := h.getInternal("/v1/insights/gaps?area="+m.area+"&min_demand=5", internalToken)
	h.wantStatus(r, 200, "gaps")
	gaps := r.Body["gaps"].([]any)
	if len(gaps) != 2 || r.Body["computed_at"] == nil {
		t.Fatalf("%v", r.Body)
	}
	top := gaps[0].(map[string]any)
	if top["category"] != "Electronics" || top["price_bracket"] != "any" || top["demand"] != float64(17) || top["supply"] != float64(3) || top["gap"] != float64(14) ||
		top["gap_index"] != 0.8235 || top["trend"] != "stable" || top["searches"] != float64(10) || top["swipes"] != float64(7) || top["intents"] != float64(0) ||
		!strings.Contains(top["recommendation"].(string), "High deficit") || dig(top, "center", "lat") == nil {
		t.Fatalf("%v", top)
	}
	if second := gaps[1].(map[string]any); second["price_bracket"] != "20k_100k" {
		t.Fatalf("biggest gap first: %v", gaps)
	}
	one, _ := h.getInternal("/v1/insights/gaps?area="+m.area+"&price_bracket=20k_100k&category=Electronics&min_gap_index=0.75&limit=1", internalToken)
	if got := one.Body["gaps"].([]any); len(got) != 1 {
		t.Fatalf("%v", one.Body)
	}
	if none, _ := h.getInternal("/v1/insights/gaps?area="+m.area+"&min_gap_index=0.9", internalToken); len(none.Body["gaps"].([]any)) != 0 {
		t.Fatalf("%v", none.Body)
	}
	for name, q := range map[string]string{"area": "?area=nope", "category": "?category=Weapons", "bracket": "?price_bracket=cheap", "min gap": "?min_gap_index=x",
		"min gap high": "?min_gap_index=2", "limit": "?limit=0", "limit high": "?limit=501", "min demand": "?min_demand=-1"} {
		if r, _ := h.getInternal("/v1/insights/gaps"+q, internalToken); r.Status != 400 {
			t.Errorf("%s: %d", name, r.Status)
		}
	}

	hist, _ := h.getInternal("/v1/insights/gaps/history?area="+m.area+"&category=Electronics", internalToken)
	h.wantStatus(hist, 200, "history")
	pts := hist.Body["points"].([]any)
	if len(pts) != 2 || hist.Body["price_bracket"] != "any" || pts[0].(map[string]any)["demand"] != float64(17) {
		t.Fatalf("%v", hist.Body)
	}
	for name, q := range map[string]string{"no area": "?category=Home", "no category": "?area=" + m.area, "days": "?area=" + m.area + "&category=Home&days=91", "days zero": "?area=" + m.area + "&category=Home&days=0"} {
		if r, _ := h.getInternal("/v1/insights/gaps/history"+q, internalToken); r.Status != 400 {
			t.Errorf("history %s: %d", name, r.Status)
		}
	}

	al, _ := h.getInternal("/v1/insights/alerts?status=open&limit=200", internalToken)
	h.wantStatus(al, 200, "alerts")
	found := 0
	for _, a := range al.Body["alerts"].([]any) {
		v := a.(map[string]any)
		if v["area"] == m.area {
			found++
			if v["status"] != "open" || v["recommendation"] == nil || dig(v, "center", "lng") == nil {
				t.Fatalf("%v", v)
			}
		}
	}
	if found != 2 {
		t.Fatalf("%d alerts for the area", found)
	}
	for _, q := range []string{"?status=closed", "?limit=0", "?limit=201"} {
		if r, _ := h.getInternal("/v1/insights/alerts"+q, internalToken); r.Status != 400 {
			t.Errorf("alerts %s: %d", q, r.Status)
		}
	}
}

func TestTheDeficitTrackerShowsWhatBuyersWantThatNobodySells(t *testing.T) {
	h := newHarness(t)
	h.srv.InternalToken = internalToken
	base := randomBase()
	_, anyListing := h.live(base, "Anchor", nil)
	area := h.areaOf(anyListing)
	cell := cellOf(base)
	u := uniq()
	wanted, rare, formula, unlocated := "industrial sewing machine "+u, "rare thing "+u, "=HYPERLINK(\"http://evil.example\",\"click\") "+u, "unlocated item "+u

	h.seedSearches(2, wanted, `{"category":"Electronics"}`, 0, cell, time.Hour)
	h.seedSearches(2, strings.ToUpper(wanted[:1])+wanted[1:], `{"category":"Home"}`, 0, cell, time.Hour) // same words, other case, another category
	h.seedSearches(1, wanted, `{"category":"Electronics"}`, 0, cell, time.Hour)
	h.seedSearches(2, rare, `{}`, 0, cell, time.Hour) // only two buyers: not shown
	h.seedSearches(3, formula, `{}`, 0, cell, time.Hour)
	h.seedSearches(4, wanted, `{}`, 3, cell, time.Hour)       // searches that found something are not a deficit
	h.seedSearches(3, wanted, `{}`, 0, cell, 10*24*time.Hour) // too old for the default window
	h.seedSearches(3, unlocated, `{"category":"Services"}`, 0, "", time.Hour)

	r, _ := h.getInternal("/v1/insights/deficit?area="+area+"&limit=1000", internalToken)
	h.wantStatus(r, 200, "deficit")
	var got []map[string]any
	for _, d := range r.Body["deficit"].([]any) {
		got = append(got, d.(map[string]any))
	}
	byQuery := map[string]map[string]any{}
	for _, d := range got {
		byQuery[d["query"].(string)] = d
	}
	w := byQuery[strings.ToLower(wanted)]
	if w == nil || w["count"] != float64(5) || w["buyers"] != float64(5) || w["area"] != area || w["suggested_category"] != "Electronics" || dig(w, "center", "lat") == nil {
		t.Fatalf("both capitalisations are one query, five zero-result searches by five buyers, most often Electronics: %v", w)
	}
	if byQuery[strings.ToLower(rare)] != nil {
		t.Fatal("a search only two buyers made must not be shown")
	}
	if len(got) != 2 {
		t.Fatalf("%d rows: %v", len(got), got)
	}

	all, _ := h.getInternal("/v1/insights/deficit?min_users=3&limit=1000", internalToken)
	foundUnlocated := false
	for _, d := range all.Body["deficit"].([]any) {
		if v := d.(map[string]any); v["query"] == unlocated {
			foundUnlocated = true
			if v["area"] != nil || v["suggested_category"] != "Services" {
				t.Fatalf("searches with no location are shown with no area: %v", v)
			}
		}
	}
	if !foundUnlocated {
		t.Fatal("a search without a location is still demand, just not placed")
	}
	if r, _ := h.getInternal("/v1/insights/deficit?area="+area+"&days=30&limit=1000", internalToken); !containsQuery(r, strings.ToLower(wanted)) {
		t.Fatal("a longer window still finds it")
	} else if w := queryRow(r, strings.ToLower(wanted)); w["count"] != float64(8) {
		t.Fatalf("a longer window adds the older searches: %v", w)
	}
	if hi, _ := h.getInternal("/v1/insights/deficit?area="+area+"&min_users=6&limit=1000", internalToken); len(hi.Body["deficit"].([]any)) != 0 {
		t.Fatalf("raising the buyer threshold hides it: %v", hi.Body)
	}
	for name, q := range map[string]string{"below the privacy floor": "?min_users=2", "zero": "?min_users=0", "days": "?days=0", "days high": "?days=91", "limit": "?limit=0",
		"format": "?format=xml", "area": "?area=nope"} {
		if r, _ := h.getInternal("/v1/insights/deficit"+q, internalToken); r.Status != 400 {
			t.Errorf("%s: %d", name, r.Status)
		}
	}
}

func containsQuery(r resp, q string) bool { return queryRow(r, q) != nil }

func queryRow(r resp, q string) map[string]any {
	for _, d := range r.Body["deficit"].([]any) {
		if v := d.(map[string]any); v["query"] == q {
			return v
		}
	}
	return nil
}

func TestTheDeficitCSVIsSafeToOpenInASpreadsheet(t *testing.T) {
	h := newHarness(t)
	h.srv.InternalToken = internalToken
	base := randomBase()
	_, anyListing := h.live(base, "Anchor", nil)
	area := h.areaOf(anyListing)
	u := uniq()
	evil := "=cmd|'/c calc'!A1 " + u
	plus, at, comma := "+1 attack "+u, "@SUM(1) "+u, `has, "quotes" `+u
	for _, q := range []string{evil, plus, at, comma, "-2 minus " + u} {
		h.seedSearches(3, q, `{"category":"Home"}`, 0, cellOf(base), time.Hour)
	}
	r, raw := h.getInternal("/v1/insights/deficit?format=csv&area="+area, internalToken)
	h.wantStatus(r, 200, "csv")
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") || !strings.Contains(r.Header.Get("Content-Disposition"), "attachment") || !strings.Contains(r.Header.Get("Content-Disposition"), ".csv") {
		t.Fatalf("%q %q", ct, r.Header.Get("Content-Disposition"))
	}
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if lines[0] != "query,area,area_lat,area_lng,count,buyers,last_seen,suggested_category" || len(lines) != 6 {
		t.Fatalf("%d lines:\n%s", len(lines), raw)
	}
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "=") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, "@") || strings.HasPrefix(line, "-") || strings.HasPrefix(line, "\"=") {
			t.Fatalf("a cell that a spreadsheet would run as a formula: %s", line)
		}
	}
	for _, want := range []string{"'=cmd|'/c calc'!A1 " + u, "'+1 attack " + u, "'@sum(1) " + u, "'-2 minus " + u, `"has, ""quotes"" ` + u + `"`} {
		if !strings.Contains(raw, strings.ToLower(want)) { // query text is compared and shown in lower case
			t.Errorf("CSV lacks %q:\n%s", strings.ToLower(want), raw)
		}
	}
	if !strings.Contains(raw, area+",") || !strings.Contains(raw, ",3,3,") || !strings.Contains(raw, ",Home") {
		t.Fatalf("area, counts and category columns:\n%s", raw)
	}
}
