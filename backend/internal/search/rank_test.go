package search

import (
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func cand(id string, sim, dist float64, ageDays float64) Candidate {
	return Candidate{ID: id, Similarity: sim, DistanceM: dist, PublishedAt: t0.Add(-time.Duration(ageDays * 24 * float64(time.Hour)))}
}

func ids(r []Ranked) []string {
	out := make([]string, len(r))
	for i, x := range r {
		out[i] = x.ID
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRankOrdersBySimilarityTimesProximityTimesRecency(t *testing.T) {
	got := Rank([]Candidate{
		cand("far", 0.9, 1900, 0),
		cand("near", 0.9, 100, 0),
		cand("old", 0.9, 100, 90),
		cand("weak", 0.6, 100, 0),
	}, Parsed{}, 2000, t0, 0, 10)
	if want := []string{"near", "weak", "old", "far"}; !eq(ids(got), want) {
		t.Fatalf("got %v want %v", ids(got), want)
	}
}

func TestRankFloorsDemoteButNeverErase(t *testing.T) {
	got := Rank([]Candidate{cand("x", 0.8, 5000, 3650)}, Parsed{}, 2000, t0, 0, 10) // outside radius, ten years old
	if len(got) != 1 {
		t.Fatal("a relevant item that is far and old must still be returned")
	}
	// proximity floor 0.2 x recency floor 0.3 x similarity 0.8
	if math.Abs(got[0].Score-0.8*0.2*(0.3+0.7*math.Exp(-3650.0/30))) > 1e-9 {
		t.Fatalf("score %v", got[0].Score)
	}
}

func TestRankDropsBelowMinimumSimilarityAndNaN(t *testing.T) {
	got := Rank([]Candidate{cand("ok", 0.5, 0, 0), cand("low", 0.4999, 0, 0), cand("nan", math.NaN(), 0, 0)}, Parsed{}, 1000, t0, 0.5, 10)
	if !eq(ids(got), []string{"ok"}) {
		t.Fatalf("got %v", ids(got))
	}
}

func TestRankBreaksTiesByIDAndHonoursLimit(t *testing.T) {
	got := Rank([]Candidate{cand("b", 0.7, 0, 0), cand("a", 0.7, 0, 0), cand("c", 0.7, 0, 0)}, Parsed{}, 1000, t0, 0, 2)
	if !eq(ids(got), []string{"a", "b"}) {
		t.Fatalf("got %v", ids(got))
	}
}

func TestRankToleratesAZeroRadiusAndFutureDates(t *testing.T) {
	c := cand("x", 0.7, 10, -5) // published "in the future" (clock skew)
	got := Rank([]Candidate{c}, Parsed{}, 0, t0, 0, 10)
	if len(got) != 1 || math.IsNaN(got[0].Score) || math.IsInf(got[0].Score, 0) {
		t.Fatalf("got %+v", got)
	}
}

func TestParsedAttributesBreakTiesButNeverOverturnALargeGap(t *testing.T) {
	p := Parsed{Category: "Electronics", Subcategory: "TVs", Condition: "used_good", Keywords: []string{"samsung", "55"}}
	match := cand("match", 0.70, 0, 0)
	match.Category, match.Subcategory, match.Condition, match.Title = "Electronics", "TVs", "used_good", "Samsung 55 inch"
	plain := cand("plain", 0.70, 0, 0)
	if got := Rank([]Candidate{plain, match}, p, 1000, t0, 0, 10); got[0].ID != "match" {
		t.Fatalf("matching listing should win a tie: %v", ids(got))
	}
	much := cand("much-better", 0.95, 0, 0)
	if got := Rank([]Candidate{match, much}, p, 1000, t0, 0, 10); got[0].ID != "much-better" {
		t.Fatalf("bonus overturned a large similarity gap: %v", ids(got))
	}
}

func TestBonusValues(t *testing.T) {
	c := Candidate{Category: "Electronics", Subcategory: "TVs", Condition: "new", Title: "Samsung TV", Description: "55 inch"}
	cases := []struct {
		name string
		p    Parsed
		want float64
	}{
		{"nothing asked", Parsed{}, 1},
		{"category", Parsed{Category: "electronics"}, 1.15},
		{"category and sub", Parsed{Category: "Electronics", Subcategory: "tvs"}, 1.20},
		{"sub without category matching", Parsed{Category: "Home", Subcategory: "TVs"}, 1},
		{"condition", Parsed{Condition: "new"}, 1.05},
		{"one keyword", Parsed{Keywords: []string{"samsung"}}, 1.05},
		{"keywords capped", Parsed{Keywords: []string{"samsung", "tv", "55", "inch"}}, 1.15},
		{"keyword in description", Parsed{Keywords: []string{"55 inch"}}, 1.05},
	}
	for _, tc := range cases {
		if got := bonus(c, tc.p); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
