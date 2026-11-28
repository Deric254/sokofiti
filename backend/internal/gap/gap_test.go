package gap

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/store"
)

type fake struct {
	searches, swipes, supply []store.GapCount
	prev                     map[store.GapKey]float64
	open                     []store.OpenGapAlert
	saved                    []store.GapRow
	savedAt, keepAfter       time.Time
}

func (f *fake) GapSearches(context.Context, time.Time) ([]store.GapCount, error) {
	return f.searches, nil
}
func (f *fake) GapSwipes(context.Context, time.Time) ([]store.GapCount, error) { return f.swipes, nil }
func (f *fake) GapSupply(context.Context) ([]store.GapCount, error)            { return f.supply, nil }
func (f *fake) PreviousGapIndexes(context.Context, time.Time, time.Time) (map[store.GapKey]float64, error) {
	return f.prev, nil
}
func (f *fake) OpenGapAlerts(context.Context) ([]store.OpenGapAlert, error) { return f.open, nil }
func (f *fake) SaveGapSnapshot(_ context.Context, at time.Time, rows []store.GapRow, keep time.Time) error {
	f.saved, f.savedAt, f.keepAfter = rows, at, keep
	return nil
}

func svc(f *fake) *Service {
	return &Service{State: f, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC) },
		Cfg: DefaultConfig(), Claim: func(context.Context, string, time.Duration) (bool, error) { return true, nil }}
}

func find(rows []store.GapRow, area, cat, bracket string) *store.GapRow {
	for i := range rows {
		if rows[i].Area == area && rows[i].Category == cat && rows[i].Bracket == bracket {
			return &rows[i]
		}
	}
	return nil
}

func TestDemandAndSupplyAreCountedPerCellAndPerAnyPrice(t *testing.T) {
	f := &fake{
		searches: []store.GapCount{
			{Area: "1:1", Category: "Electronics", Bracket: "20k_100k", N: 6},
			{Area: "1:1", Category: "Electronics", Bracket: "", N: 4}, // named no budget: only the any-price row
			{Area: "1:1", Category: "Electronics", Bracket: "lt_1k", N: 1},
		},
		swipes: []store.GapCount{{Area: "1:1", Category: "Electronics", Bracket: "20k_100k", N: 5}},
		supply: []store.GapCount{{Area: "1:1", Category: "Electronics", Bracket: "20k_100k", N: 3}, {Area: "2:2", Category: "Home", Bracket: "lt_1k", N: 7}},
	}
	rows, err := svc(f).Compute(context.Background(), svc(f).Now())
	if err != nil {
		t.Fatal(err)
	}
	any := find(rows, "1:1", "Electronics", "any")
	if any == nil || any.Searches != 11 || any.Swipes != 5 || any.Demand != 16 || any.Supply != 3 || any.GapIndex != 0.8125 {
		t.Fatalf("any-price row: %+v", any)
	}
	mid := find(rows, "1:1", "Electronics", "20k_100k")
	if mid == nil || mid.Searches != 6 || mid.Swipes != 5 || mid.Demand != 11 || mid.Supply != 3 || mid.GapIndex != 0.7273 {
		t.Fatalf("bracket row: %+v", mid)
	}
	if low := find(rows, "1:1", "Electronics", "lt_1k"); low == nil || low.Demand != 1 || low.Supply != 0 || low.GapIndex != 1 {
		t.Fatalf("a bracket with demand and no supply has gap index 1: %+v", low)
	}
	if find(rows, "1:1", "Electronics", "gte_100k") != nil {
		t.Fatal("a cell with neither demand nor supply must not exist")
	}
	oversupplied := find(rows, "2:2", "Home", "any")
	if oversupplied == nil || oversupplied.Demand != 0 || oversupplied.Supply != 7 || oversupplied.GapIndex != -7 {
		t.Fatalf("supply with no demand: %+v (gap = demand - supply over max(demand, 1))", oversupplied)
	}
}

func TestUnplaceableCountsAreIgnored(t *testing.T) {
	f := &fake{searches: []store.GapCount{{Area: "nope", Category: "Home", N: 5}, {Area: "1:1", Category: "", N: 5}, {Area: "1:1", Category: "Home", N: 0}, {Area: "1:1", Category: "Home", N: -2}}}
	rows, _ := svc(f).Compute(context.Background(), svc(f).Now())
	if len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}
}

func TestTrendComparesWithAnEarlierSnapshot(t *testing.T) {
	key := store.GapKey{Area: "1:1", Category: "Electronics", Bracket: "any"}
	counts := func() *fake {
		return &fake{searches: []store.GapCount{{Area: "1:1", Category: "Electronics", N: 10}}, supply: []store.GapCount{{Area: "1:1", Category: "Electronics", Bracket: "5k_20k", N: 2}}}
	}
	for name, tc := range map[string]struct {
		prev map[store.GapKey]float64
		want string
	}{
		"no earlier snapshot": {nil, "stable"},
		"was lower":           {map[store.GapKey]float64{key: 0.5}, "increasing"},
		"was higher":          {map[store.GapKey]float64{key: 0.95}, "decreasing"},
		"within the margin":   {map[store.GapKey]float64{key: 0.77}, "stable"}, // now 0.8
		"exactly the margin":  {map[store.GapKey]float64{key: 0.75}, "stable"},
	} {
		f := counts()
		f.prev = tc.prev
		rows, _ := svc(f).Compute(context.Background(), svc(f).Now())
		if got := find(rows, "1:1", "Electronics", "any").Trend; got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

func TestFiringNeedsBothAHighIndexAndEnoughDemand(t *testing.T) {
	c := DefaultConfig()
	for _, tc := range []struct {
		idx    float64
		demand int
		want   bool
	}{{0.71, 51, true}, {0.7, 51, false}, {0.71, 50, false}, {1, 1000, true}, {0.99, 10, false}, {-3, 500, false}} {
		if got := c.Firing(store.GapRow{GapIndex: tc.idx, Demand: tc.demand}); got != tc.want {
			t.Errorf("%+v -> %v", tc, got)
		}
	}
}

func TestRecommendationNamesTheOpportunity(t *testing.T) {
	if got := Recommendation("Electronics", "any", 200, 0); got != "Import opportunity: 200 buyers searching or saving Electronics, 0 listings." {
		t.Fatal(got)
	}
	got := Recommendation("Home", "5k_20k", 80, 4)
	if !strings.Contains(got, "High deficit") || !strings.Contains(got, "KES 5,000-20,000") || !strings.Contains(got, "only 4 listings") {
		t.Fatal(got)
	}
	for _, b := range []string{"any", "lt_1k", "1k_5k", "5k_20k", "20k_100k", "gte_100k"} {
		if _, ok := bracketLabel[b]; !ok {
			t.Errorf("no label for %s", b)
		}
	}
}

func TestOnlyCellsWithEnoughDemandAreStoredAndOldSnapshotsAreDropped(t *testing.T) {
	f := &fake{searches: []store.GapCount{{Area: "1:1", Category: "Home", N: 4}, {Area: "1:1", Category: "Food", N: 5}}}
	s := svc(f)
	// no Emitter: nothing fires, so none is needed
	res, err := s.RunOnce(context.Background())
	if err != nil || res.Rows != 2 || res.Stored != 1 || len(f.saved) != 1 || f.saved[0].Category != "Food" {
		t.Fatalf("%+v %v %+v", res, err, f.saved)
	}
	if !f.savedAt.Equal(s.Now()) || !f.keepAfter.Equal(s.Now().Add(-90*24*time.Hour)) {
		t.Fatalf("snapshot time %v, keep after %v", f.savedAt, f.keepAfter)
	}
}

func TestAnotherReplicaThatAlreadyDidTheWindowMeansSkip(t *testing.T) {
	f := &fake{searches: []store.GapCount{{Area: "1:1", Category: "Home", N: 9}}}
	s := svc(f)
	var keys []string
	s.Claim = func(_ context.Context, k string, _ time.Duration) (bool, error) {
		keys = append(keys, k)
		return false, nil
	}
	res, err := s.RunOnce(context.Background())
	if err != nil || !res.Skipped || f.saved != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if len(keys) != 1 || keys[0] != "gap:2026-11-22T12:00:00Z" {
		t.Fatalf("the claim is per 15-minute window: %v", keys)
	}
}
