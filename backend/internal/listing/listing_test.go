package listing

import (
	"testing"
	"time"
)

func TestParseMarkups(t *testing.T) {
	m, err := ParseMarkups(" electronics=8, Food = 12.5 ,")
	if err != nil || m["Electronics"] != 8 || m["Food"] != 12.5 || len(m) != 2 {
		t.Fatalf("%v %v", m, err)
	}
	if m, err := ParseMarkups(""); err != nil || len(m) != 0 {
		t.Fatalf("empty: %v %v", m, err)
	}
	for _, bad := range []string{"Electronics", "Electronics=", "Electronics=abc", "Electronics=4.9", "Electronics=20.1", "Weapons=10", "=10", "Food=NaN", "Food=-5"} {
		if _, err := ParseMarkups(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, edge := range []string{"Food=5", "Food=20"} {
		if _, err := ParseMarkups(edge); err != nil {
			t.Errorf("%q (the spec's allowed 5-20%% range, inclusive) rejected: %v", edge, err)
		}
	}
}

func TestMarkupForAndTerm(t *testing.T) {
	c := Config{Markups: map[string]float64{"Home": 15}}
	if c.MarkupFor("Home") != 15 || c.MarkupFor("Fashion") != DefaultMarkup || (Config{}).MarkupFor("Home") != DefaultMarkup {
		t.Fatal("markup lookup")
	}
	at := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	if got := c.ExpiresAt(at); !got.Equal(at.Add(30 * 24 * time.Hour)) {
		t.Fatalf("default term: %v", got)
	}
	if got := (Config{TTL: 7 * 24 * time.Hour}).ExpiresAt(at); !got.Equal(at.Add(7 * 24 * time.Hour)) {
		t.Fatalf("custom term: %v", got)
	}
}

func TestWithinShopBoundaryIsOneHundredMetres(t *testing.T) {
	const lat, lng = -1.2186, 36.8856
	// 1 degree of latitude is ~111.2 km, so 0.00089 deg is ~99 m and 0.00091 deg is ~101 m
	if d, ok := WithinShop(lat, lng, lat+0.00089, lng); !ok || d < 98 || d > 100 {
		t.Fatalf("99 m: %v %v", d, ok)
	}
	if d, ok := WithinShop(lat, lng, lat+0.00091, lng); ok || d < 100 || d > 102 {
		t.Fatalf("101 m: %v %v", d, ok)
	}
	if _, ok := WithinShop(lat, lng, lat, lng); !ok {
		t.Fatal("same point must be within range")
	}
	if _, ok := WithinShop(lat, lng, lat+1, lng+1); ok {
		t.Fatal("150 km away accepted")
	}
}
