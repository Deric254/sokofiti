// Package listing holds the marketplace rules for listings that are not tied to HTTP or storage:
// pricing markup, listing term, and the shop-location rule.
package listing

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/capture"
	"github.com/dericbi/sokofiti/backend/internal/enrich"
)

const (
	DefaultMarkup    = 10.0 // percent added to the base price for buyers (spec 1.6)
	MinMarkup        = 5.0
	MaxMarkup        = 20.0
	MaxShopDistanceM = 100.0 // a listing must be within 100 m of the registered shop (spec 1.5)
	DefaultTTL       = 30 * 24 * time.Hour
)

// Config is the operator's choice of listing policy.
type Config struct {
	Markups               map[string]float64 // per-category markup percent; others use DefaultMarkup
	TTL                   time.Duration      // how long a published listing stays live before it expires
	RequireVerifiedSeller bool               // only verified (activated) shops may publish
}

// MarkupFor returns the markup percent for a category.
func (c Config) MarkupFor(category string) float64 {
	if m, ok := c.Markups[category]; ok {
		return m
	}
	return DefaultMarkup
}

func (c Config) term() time.Duration {
	if c.TTL <= 0 {
		return DefaultTTL
	}
	return c.TTL
}

// ExpiresAt is when a listing published (or renewed) at t ends.
func (c Config) ExpiresAt(t time.Time) time.Time { return t.Add(c.term()) }

// ParseMarkups reads "Electronics=8,Food=12.5". Categories must exist in the taxonomy and
// percentages must be within the spec's 5-20% range.
func ParseMarkups(s string) (map[string]float64, error) {
	out := map[string]float64{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, val, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("markup %q must be Category=percent", part)
		}
		cat := categoryName(strings.TrimSpace(name))
		if cat == "" {
			return nil, fmt.Errorf("markup: unknown category %q", name)
		}
		pct, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil || !(pct >= MinMarkup && pct <= MaxMarkup) { // written positively: NaN fails every comparison
			return nil, fmt.Errorf("markup for %s must be a number from %v to %v", cat, MinMarkup, MaxMarkup)
		}
		out[cat] = pct
	}
	return out, nil
}

func categoryName(name string) string {
	for _, c := range enrich.Taxonomy {
		if strings.EqualFold(c.Name, name) {
			return c.Name
		}
	}
	return ""
}

// WithinShop reports the distance in metres between a listing's location and the shop's registered
// location, and whether it is within the allowed 100 m.
func WithinShop(shopLat, shopLng, lat, lng float64) (float64, bool) {
	d := capture.DistanceM(capture.LatLng{Lat: shopLat, Lng: shopLng}, capture.LatLng{Lat: lat, Lng: lng})
	return d, d <= MaxShopDistanceM
}
