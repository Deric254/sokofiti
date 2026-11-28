// Package enrich turns a live photo into a validated listing title, description, category and
// condition using the LLM chain. Model output is untrusted: it is validated against the
// taxonomy and sanitised before it is used anywhere.
package enrich

import "strings"

type category struct {
	Name string
	Subs []string
}

// Taxonomy is the SokoFiti category tree (spec 1.3). Order is stable: it is part of the
// cacheable prompt prefix.
var Taxonomy = []category{
	{"Electronics", []string{"Phones", "TVs", "Laptops", "Audio", "Accessories", "Cameras"}},
	{"Fashion", []string{"Men", "Women", "Kids", "Shoes", "Bags", "Jewelry"}},
	{"Home", []string{"Furniture", "Kitchen", "Decor", "Bedding", "Appliances"}},
	{"Food", []string{"Fresh", "Packaged", "Beverages", "Bulk"}},
	{"Agriculture", []string{"Seeds", "Feed", "Tools", "Livestock"}},
	{"Services", []string{"Repair", "Installation", "Transport", "Tutoring"}},
	{"Vehicles", []string{"Cars", "Motorbikes", "Parts", "Bicycles"}},
	{"Other", []string{"Miscellaneous"}},
}

var Conditions = []string{"new", "used_like_new", "used_good", "used_fair"}

// Canonical returns the taxonomy's spelling of a category/subcategory pair (case-insensitive).
func Canonical(cat, sub string) (string, string, bool) { return canonical(cat, sub) }

// canonical returns the taxonomy's spelling of category/sub, matching case-insensitively.
func canonical(cat, sub string) (string, string, bool) {
	for _, c := range Taxonomy {
		if !strings.EqualFold(c.Name, strings.TrimSpace(cat)) {
			continue
		}
		for _, s := range c.Subs {
			if strings.EqualFold(s, strings.TrimSpace(sub)) {
				return c.Name, s, true
			}
		}
	}
	return "", "", false
}

func taxonomyText() string {
	var b strings.Builder
	for i, c := range Taxonomy {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(c.Name + " > " + strings.Join(c.Subs, ", "))
	}
	return b.String()
}
