// Package deck assembles the buyer's card deck (spec 7.1-7.2). It is pure and deterministic given a
// seed: no database, no clock, no randomness of its own, so every allocation rule can be tested.
package deck

import (
	"math"
	"math/rand"
	"sort"
	"time"
)

const (
	// Size is the number of cards per deck. Pattern marks each position: false = organic slot,
	// true = global slot (spec: slots 1,4,7,10 organic; 2,3,5,6,8,9 global).
	Size = 10

	SlotOrganic = "organic"
	SlotGlobal  = "global"
)

var pattern = [Size]bool{false, true, true, false, true, true, false, true, true, false}

// Candidate is a listing eligible for the buyer's deck.
type Candidate struct {
	ListingID   string
	SellerID    string
	DistanceM   float64
	PublishedAt time.Time
	Boost       float64 // normalised 0..1; 0 for organic listings that are not boosted
	Source      string  // "organic" or "indexed"
	Impressions int
}

// Slot is one card in the assembled deck plus why it is there.
type Slot struct {
	Position int // 1-based
	Candidate
	Type         string // SlotOrganic or SlotGlobal: which pool it came from
	Score        float64
	BoostApplied float64 // the boost's contribution to Score (0 if none, capped)
	New          bool    // shown under the first-100-impressions rule
}

// Params are the tunable weights. Defaults follow the spec.
type Params struct {
	WProximity, WRecency, WBoost float64
	RecencyDays                  float64 // age at which recency has decayed to 1/e
	SellerCap                    int     // max cards per seller in the global slots
	BoostShare                   float64 // max share of global slots that may be boosted
	NewImpressionLimit           int     // a listing is "new" until it has this many impressions
	MaxNew                       int     // new listings injected per deck
}

func DefaultParams() Params {
	return Params{WProximity: 0.6, WRecency: 0.4, WBoost: 0.3, RecencyDays: 14, SellerCap: 2,
		BoostShare: 0.3, NewImpressionLimit: 100, MaxNew: 2}
}

// Input is everything Assemble needs.
type Input struct {
	Organic []Candidate // source=organic candidates in radius
	Global  []Candidate // all candidates in radius (organic + indexed + boosted)
	New     []Candidate // additional new-listing candidates in radius (may overlap Global)
	RadiusM float64
	Now     time.Time
	Seed    int64
	Params  Params
}

type scored struct {
	c            Candidate
	score        float64
	base         float64 // proximity + recency contribution, without boost
	boostApplied float64
}

func (p Params) score(c Candidate, radiusM float64, now time.Time) scored {
	if radiusM <= 0 {
		radiusM = 1
	}
	prox := clamp01(1 - c.DistanceM/radiusM)
	days := math.Max(0, now.Sub(c.PublishedAt).Hours()/24)
	rec := math.Exp(-days / p.RecencyDays)
	base := p.WProximity*prox + p.WRecency*rec
	// A boost can never outweigh what proximity and recency already contribute (spec 7.1).
	bc := math.Min(p.WBoost*clamp01(c.Boost), base)
	if c.Boost <= 0 {
		bc = 0
	}
	return scored{c: c, score: base + bc, base: base, boostApplied: bc}
}

// Assemble builds one deck. With enough supply it returns exactly 4 organic and 6 global cards,
// no seller holding more than SellerCap global slots, boosted cards limited to BoostShare of the
// global slots, and up to MaxNew new listings placed ahead of everything else in the global slots.
// With less supply the deck is shorter or the missing slots are filled from the other pool.
func Assemble(in Input) []Slot {
	p := in.Params
	rng := rand.New(rand.NewSource(in.Seed))

	organic := sortedByID(in.Organic)
	chosen := sampleByProximity(organic, organicSlots(), in.RadiusM, rng)
	taken := map[string]bool{}
	for _, c := range chosen {
		taken[c.ListingID] = true
	}

	pool := map[string]Candidate{}
	for _, c := range append(append([]Candidate{}, in.Global...), in.New...) {
		if !taken[c.ListingID] {
			pool[c.ListingID] = c
		}
	}
	ranked := make([]scored, 0, len(pool))
	for _, c := range pool {
		ranked = append(ranked, p.score(c, in.RadiusM, in.Now))
	}
	sort.Slice(ranked, func(i, j int) bool { return lessScore(ranked[i], ranked[j], func(s scored) float64 { return s.score }) })

	globalPicked := pickGlobal(ranked, globalSlots(), p)
	for _, g := range globalPicked {
		taken[g.c.ListingID] = true
	}

	organicSlotsList := make([]Slot, 0, 4)
	for _, c := range chosen {
		s := p.score(c, in.RadiusM, in.Now)
		organicSlotsList = append(organicSlotsList, Slot{Candidate: c, Type: SlotOrganic, Score: s.score, BoostApplied: s.boostApplied})
	}
	globalSlotsList := make([]Slot, 0, 6)
	for _, g := range globalPicked {
		globalSlotsList = append(globalSlotsList, Slot{Candidate: g.c, Type: SlotGlobal, Score: g.score, BoostApplied: g.boostApplied,
			New: isNew(g.c, p)})
	}

	// Short supply: fill an empty organic position from the best leftover global candidate and vice
	// versa, so the deck is as full as the supply allows. The slot keeps the type of the pool it came from.
	leftover := make([]scored, 0)
	for _, r := range ranked {
		if !taken[r.c.ListingID] {
			leftover = append(leftover, r)
		}
	}
	for len(organicSlotsList) < organicSlots() && len(leftover) > 0 {
		r := leftover[0]
		leftover = leftover[1:]
		organicSlotsList = append(organicSlotsList, Slot{Candidate: r.c, Type: SlotGlobal, Score: r.score, BoostApplied: r.boostApplied, New: isNew(r.c, p)})
	}
	if len(globalSlotsList) < globalSlots() {
		for _, c := range organic {
			if len(globalSlotsList) == globalSlots() {
				break
			}
			if !taken[c.ListingID] && !contains(chosen, c.ListingID) {
				s := p.score(c, in.RadiusM, in.Now)
				globalSlotsList = append(globalSlotsList, Slot{Candidate: c, Type: SlotOrganic, Score: s.score, BoostApplied: s.boostApplied})
				taken[c.ListingID] = true
			}
		}
	}

	out := make([]Slot, 0, Size)
	oi, gi := 0, 0
	for _, isGlobal := range pattern {
		var s Slot
		switch {
		case !isGlobal && oi < len(organicSlotsList):
			s, oi = organicSlotsList[oi], oi+1
		case isGlobal && gi < len(globalSlotsList):
			s, gi = globalSlotsList[gi], gi+1
		case !isGlobal && gi < len(globalSlotsList): // organic position, organic pool exhausted
			s, gi = globalSlotsList[gi], gi+1
		case isGlobal && oi < len(organicSlotsList):
			s, oi = organicSlotsList[oi], oi+1
		default:
			continue
		}
		s.Position = len(out) + 1
		out = append(out, s)
	}
	return out
}

func organicSlots() int {
	n := 0
	for _, g := range pattern {
		if !g {
			n++
		}
	}
	return n
}
func globalSlots() int { return Size - organicSlots() }

func isNew(c Candidate, p Params) bool { return c.Impressions < p.NewImpressionLimit }

// pickGlobal fills the global slots: new listings first (so a boost can never bury one during its
// test window), then by score, honouring the per-seller cap and the boost share.
func pickGlobal(ranked []scored, n int, p Params) []scored {
	maxBoosted := int(p.BoostShare * float64(n))
	perSeller := map[string]int{}
	boosted := 0
	var out []scored
	picked := map[string]bool{}
	can := func(s scored) bool {
		return !picked[s.c.ListingID] && perSeller[s.c.SellerID] < p.SellerCap && (s.c.Boost <= 0 || boosted < maxBoosted)
	}
	take := func(s scored) {
		picked[s.c.ListingID] = true
		perSeller[s.c.SellerID]++
		if s.c.Boost > 0 {
			boosted++
		}
		out = append(out, s)
	}

	var fresh []scored
	for _, r := range ranked {
		if isNew(r.c, p) {
			fresh = append(fresh, r)
		}
	}
	// among new listings the best by merit (proximity + recency) go first, not the best paid
	sort.Slice(fresh, func(i, j int) bool { return lessScore(fresh[i], fresh[j], func(s scored) float64 { return s.base }) })
	for _, r := range fresh {
		if len(out) >= min(p.MaxNew, n) {
			break
		}
		if can(r) {
			take(r)
		}
	}
	for _, r := range ranked {
		if len(out) >= n {
			break
		}
		if can(r) {
			take(r)
		}
	}
	return out
}

// sampleByProximity draws k candidates without replacement, nearer ones more likely
// (Efraimidis-Spirakis weighted sampling), deterministically for a given rng.
func sampleByProximity(cands []Candidate, k int, radiusM float64, rng *rand.Rand) []Candidate {
	if radiusM <= 0 {
		radiusM = 1
	}
	type keyed struct {
		c   Candidate
		key float64
	}
	ks := make([]keyed, len(cands))
	for i, c := range cands {
		w := clamp01(1-c.DistanceM/radiusM) + 0.05 // a floor, so far-away candidates are possible but rare
		ks[i] = keyed{c, math.Pow(rng.Float64(), 1/w)}
	}
	sort.SliceStable(ks, func(i, j int) bool { return ks[i].key > ks[j].key })
	out := make([]Candidate, 0, k)
	for i := 0; i < len(ks) && i < k; i++ {
		out = append(out, ks[i].c)
	}
	return out
}

// lessScore orders by the chosen value descending, then by id so results never depend on map order.
func lessScore(a, b scored, v func(scored) float64) bool {
	if va, vb := v(a), v(b); va != vb {
		return va > vb
	}
	return a.c.ListingID < b.c.ListingID
}

func sortedByID(in []Candidate) []Candidate {
	out := append([]Candidate(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].ListingID < out[j].ListingID })
	return out
}

func contains(cs []Candidate, id string) bool {
	for _, c := range cs {
		if c.ListingID == id {
			return true
		}
	}
	return false
}

func clamp01(v float64) float64 { return math.Min(1, math.Max(0, v)) }
