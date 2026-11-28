package gapkey

import "testing"

func TestAreaOfBucketsTheRoundedCell(t *testing.T) {
	cases := []struct {
		lat, lng float64
		want     string
	}{
		{-1.28, 36.82, "-26:736"},     // Nairobi CBD
		{-1.2833, 36.8167, "-26:736"}, // rounded to the 0.01 cell first
		{0, 0, "0:0"},
		{0.04, 0.04, "0:0"},
		{0.05, 0.05, "1:1"},   // the first cell of the next area
		{0.049, 0.049, "1:1"}, // rounds up to that cell
		{-0.01, -0.04, "-1:-1"},
		{-0.05, -0.05, "-1:-1"},
		{-0.06, -0.06, "-2:-2"},
		{-4.05, 39.67, "-81:793"}, // Mombasa
	}
	for _, c := range cases {
		if got := AreaOf(c.lat, c.lng); got != c.want {
			t.Errorf("AreaOf(%v, %v) = %s, want %s", c.lat, c.lng, got, c.want)
		}
	}
}

func TestAreaCenterIsInsideItsAreaAndRoundTrips(t *testing.T) {
	for _, id := range []string{"-26:736", "0:0", "1:1", "-1:-1", "-81:793"} {
		lat, lng, ok := AreaCenter(id)
		if !ok {
			t.Fatalf("%s", id)
		}
		if got := AreaOf(lat, lng); got != id {
			t.Errorf("the centre of %s lies in %s (%v, %v)", id, got, lat, lng)
		}
	}
	if lat, lng, _ := AreaCenter("-26:736"); lat != -1.275 || lng != 36.825 {
		t.Errorf("centre %v %v", lat, lng)
	}
	for _, bad := range []string{"", "x", "1", "1:", ":1", "1:2:3", "a:b", "99999:1", "1:99999999"} {
		if _, _, ok := AreaCenter(bad); ok || ValidArea(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestBracketBoundaries(t *testing.T) {
	cases := map[float64]string{0: "lt_1k", 999.99: "lt_1k", 1000: "1k_5k", 4999.99: "1k_5k", 5000: "5k_20k", 19999: "5k_20k",
		20000: "20k_100k", 99999.99: "20k_100k", 100000: "gte_100k", 5_000_000: "gte_100k"}
	for kes, want := range cases {
		if got := BracketOfKES(kes); got != want || !ValidBracket(got) {
			t.Errorf("%v -> %s, want %s", kes, got, want)
		}
	}
	if !ValidBracket(Any) || ValidBracket("") || ValidBracket("cheap") {
		t.Error("bracket names")
	}
}
