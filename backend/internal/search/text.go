package search

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxTokens = 8

var stopwords = map[string]bool{
	"a": true, "an": true, "the": true, "i": true, "me": true, "my": true, "we": true, "you": true, "your": true,
	"need": true, "want": true, "looking": true, "look": true, "for": true, "to": true, "of": true, "in": true,
	"on": true, "at": true, "and": true, "or": true, "with": true, "that": true, "is": true, "are": true, "it": true,
	"this": true, "please": true, "some": true, "something": true, "any": true, "find": true, "get": true, "buy": true,
	"cheap": true, "good": true, "best": true, "near": true, "nearby": true, "under": true, "over": true,
}

// Tokens returns the words worth matching literally: the query's words plus the parser's keywords,
// lower-cased, letters and digits only, without filler words, at most eight. Because tokens hold
// nothing but letters and digits they can be embedded in a SQL LIKE pattern without escaping.
func Tokens(query string, p Parsed) []string {
	var out []string
	seen := map[string]bool{}
	add := func(text string) {
		for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			if utf8.RuneCountInString(w) < 2 || stopwords[w] || seen[w] || len(out) >= maxTokens {
				continue
			}
			seen[w] = true
			out = append(out, w)
		}
	}
	add(query)
	for _, k := range p.Keywords {
		add(k)
	}
	return out
}

// TextScore turns a text match into the 0..1 similarity Rank expects. A listing containing none of
// the tokens keeps only its trigram similarity; one containing some scores at least 0.25, rising to
// 1 when it contains them all.
func TextScore(tokens []string, title, description string, trigram float64) float64 {
	trigram = clamp01(trigram)
	if len(tokens) == 0 {
		return trigram
	}
	text := strings.ToLower(title + " " + description)
	hits := 0
	for _, t := range tokens {
		if strings.Contains(text, t) {
			hits++
		}
	}
	if hits == 0 {
		return trigram
	}
	return math.Max(trigram, clamp01(0.25+0.75*float64(hits)/float64(len(tokens))))
}
