// Package gapkey defines what the supply-demand gap is measured over: an area (a square of the map) and a
// price bracket. It is a leaf package so that SQL, the reducers and the job all use the same definitions.
package gapkey

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// An area is a square of 5 x 5 of the 0.01-degree cells (about 1 km) that search locations are already
// rounded to: roughly 5.5 km on a side. There is no neighbourhood gazetteer yet, so this grid stands in
// for "neighbourhood". An area id is "i:j", the floor of the cell's latitude and longitude divided by five,
// e.g. Nairobi CBD (-1.28, 36.82) is area "-26:736".
const cellsPerArea = 5

var areaRe = regexp.MustCompile(`^-?[0-9]{1,4}:-?[0-9]{1,5}$`)

// ValidArea reports whether s is an area id.
func ValidArea(s string) bool { return areaRe.MatchString(s) }

// AreaOf returns the area containing a position. Positions are first rounded to the 0.01-degree cell, half
// away from zero, then bucketed: the same as AreaSQL for positions given to two decimals, as search cells
// are (a longer fraction can round differently in its last digit between float and decimal arithmetic).
func AreaOf(lat, lng float64) string {
	return fmt.Sprintf("%d:%d", bucket(lat), bucket(lng))
}

func bucket(deg float64) int { return int(math.Floor(math.Round(deg*100) / cellsPerArea)) }

// AreaCenter returns the middle of an area, for drawing it on a map.
func AreaCenter(id string) (lat, lng float64, ok bool) {
	if !ValidArea(id) {
		return 0, 0, false
	}
	i, j, _ := strings.Cut(id, ":")
	a, err1 := strconv.Atoi(i)
	b, err2 := strconv.Atoi(j)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	centre := func(n int) float64 { return (float64(n)*cellsPerArea + cellsPerArea/2.0) / 100 }
	return centre(a), centre(b), true
}

// AreaSQL is the SQL expression that gives the area id of a latitude and longitude, both numeric expressions.
func AreaSQL(lat, lng string) string {
	return fmt.Sprintf("floor(round((%s)::NUMERIC * 100) / %d)::INT::TEXT || ':' || floor(round((%s)::NUMERIC * 100) / %d)::INT::TEXT",
		lat, cellsPerArea, lng, cellsPerArea)
}

// Brackets are the price bands in Kenyan shillings; "any" is every price at once and always exists.
const Any = "any"

var Brackets = []string{Any, "lt_1k", "1k_5k", "5k_20k", "20k_100k", "gte_100k"}

// ValidBracket reports whether s is a bracket name.
func ValidBracket(s string) bool {
	for _, b := range Brackets {
		if b == s {
			return true
		}
	}
	return false
}

// BracketOfKES places a price in shillings in its band.
func BracketOfKES(kes float64) string {
	switch {
	case kes < 1000:
		return "lt_1k"
	case kes < 5000:
		return "1k_5k"
	case kes < 20000:
		return "5k_20k"
	case kes < 100000:
		return "20k_100k"
	}
	return "gte_100k"
}

// BracketSQL is the SQL expression equivalent to BracketOfKES for a numeric expression in shillings;
// it is NULL when the expression is.
func BracketSQL(kes string) string {
	return fmt.Sprintf(`CASE WHEN (%[1]s) IS NULL THEN NULL WHEN (%[1]s) < 1000 THEN 'lt_1k' WHEN (%[1]s) < 5000 THEN '1k_5k'
		WHEN (%[1]s) < 20000 THEN '5k_20k' WHEN (%[1]s) < 100000 THEN '20k_100k' ELSE 'gte_100k' END`, kes)
}
