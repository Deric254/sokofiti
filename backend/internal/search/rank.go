package search

import (
	"math"
	"sort"
	"strings"
	"time"
)

// QueryInstruction is the retrieval prefix BGE models expect on short search queries (not on documents).
const QueryInstruction = "Represent this sentence for searching relevant passages: "

// Candidate is a listing that matched, with how well.
type Candidate struct {
	ID          string
	Similarity  float64 // cosine similarity (vector search) or text-match score (fallback), 0..1
	DistanceM   float64
	PublishedAt time.Time
	Category    string
	Subcategory string
	Condition   string
	Title       string
	Description string
}

type Ranked struct {
	Candidate
	Score float64
}

// Rank orders candidates by similarity x proximity x recency (spec 3.4), nudged by how well they
// match the attributes the parser extracted. Candidates below minSimilarity are dropped. Proximity and
// recency are floored (0.2 and 0.3) so a very relevant item that is far or old is demoted, never erased.
func Rank(cands []Candidate, p Parsed, radiusM float64, now time.Time, minSimilarity float64, limit int) []Ranked {
	if radiusM <= 0 {
		radiusM = 1
	}
	out := make([]Ranked, 0, len(cands))
	for _, c := range cands {
		if c.Similarity < minSimilarity || math.IsNaN(c.Similarity) {
			continue
		}
		prox := 0.2 + 0.8*clamp01(1-c.DistanceM/radiusM)
		ageDays := math.Max(0, now.Sub(c.PublishedAt).Hours()/24)
		rec := 0.3 + 0.7*math.Exp(-ageDays/30)
		out = append(out, Ranked{Candidate: c, Score: c.Similarity * prox * rec * bonus(c, p)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// bonus is 1 plus small rewards for matching what the buyer asked for. It never overturns a large
// similarity gap; it breaks ties between comparable items.
func bonus(c Candidate, p Parsed) float64 {
	b := 1.0
	if p.Category != "" && strings.EqualFold(c.Category, p.Category) {
		b += 0.15
		if p.Subcategory != "" && strings.EqualFold(c.Subcategory, p.Subcategory) {
			b += 0.05
		}
	}
	if p.Condition != "" && c.Condition == p.Condition {
		b += 0.05
	}
	text := strings.ToLower(c.Title + " " + c.Description)
	hits := 0.0
	for _, k := range p.Keywords {
		if strings.Contains(text, strings.ToLower(k)) {
			hits++
		}
	}
	return b + math.Min(0.15, 0.05*hits)
}

func clamp01(v float64) float64 { return math.Min(1, math.Max(0, v)) }
