package deck

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

var now = time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)

func cand(id, seller string, distM, ageDays, boost float64, impressions int) Candidate {
	return Candidate{ListingID: id, SellerID: seller, DistanceM: distM, PublishedAt: now.Add(-time.Duration(ageDays*24) * time.Hour),
		Boost: boost, Source: "organic", Impressions: impressions}
}

// many builds n distinct-seller established candidates at increasing distance.
func many(prefix string, n int) []Candidate {
	out := make([]Candidate, n)
	for i := range out {
		out[i] = cand(fmt.Sprintf("%s%02d", prefix, i), fmt.Sprintf("s-%s%02d", prefix, i), float64(100+i*40), float64(i), 0, 500)
	}
	return out
}

func input(organic, global []Candidate, seed int64) Input {
	return Input{Organic: organic, Global: append(append([]Candidate{}, organic...), global...), RadiusM: 2000, Now: now, Seed: seed, Params: DefaultParams()}
}

func count(d []Slot, f func(Slot) bool) (n int) {
	for _, s := range d {
		if f(s) {
			n++
		}
	}
	return
}

func TestFullSupplyGivesFourOrganicAndSixGlobalInTheSpecPattern(t *testing.T) {
	org, glob := many("o", 30), many("g", 30)
	d := Assemble(input(org, glob, 1))
	if len(d) != 10 {
		t.Fatalf("deck size %d", len(d))
	}
	for _, s := range d {
		wantOrganic := s.Position == 1 || s.Position == 4 || s.Position == 7 || s.Position == 10
		if (s.Type == SlotOrganic) != wantOrganic {
			t.Errorf("position %d has type %s; organic slots are 1, 4, 7, 10", s.Position, s.Type)
		}
	}
	if o := count(d, func(s Slot) bool { return s.Type == SlotOrganic }); o != 4 {
		t.Fatalf("%d organic slots, want exactly 4", o)
	}
}

func TestOrganicSlotsOnlyHoldOrganicListings(t *testing.T) {
	org := many("o", 10)
	idx := many("i", 40)
	for i := range idx {
		idx[i].Source, idx[i].DistanceM = "indexed", 50 // indexed vendors are nearest and best-scored
	}
	for seed := int64(0); seed < 40; seed++ {
		for _, s := range Assemble(input(org, idx, seed)) {
			if s.Type == SlotOrganic && s.Source != "organic" {
				t.Fatalf("seed %d: organic slot holds a %s listing", seed, s.Source)
			}
		}
	}
}

func TestPerSellerCapInGlobalSlots(t *testing.T) {
	var org []Candidate
	for i := 0; i < 12; i++ { // one prolific seller owns the nearest listings
		org = append(org, cand(fmt.Sprintf("a%02d", i), "big-seller", float64(50+i*10), 1, 0, 500))
	}
	glob := many("g", 20)
	for seed := int64(0); seed < 30; seed++ {
		d := Assemble(input(org, glob, seed))
		if n := count(d, func(s Slot) bool { return s.Type == SlotGlobal && s.SellerID == "big-seller" }); n > 2 {
			t.Fatalf("seed %d: one seller holds %d of the 6 global slots, max is 2", seed, n)
		}
		if g := count(d, func(s Slot) bool { return s.Type == SlotGlobal }); g != 6 {
			t.Fatalf("seed %d: %d global slots", seed, g)
		}
	}
}

func TestBoostShareIsCapped(t *testing.T) {
	org := many("o", 10)
	var boosted []Candidate
	for i := 0; i < 20; i++ {
		boosted = append(boosted, cand(fmt.Sprintf("b%02d", i), fmt.Sprintf("bs%02d", i), 100, 1, 1, 500))
	}
	for seed := int64(0); seed < 20; seed++ {
		d := Assemble(input(org, boosted, seed))
		if n := count(d, func(s Slot) bool { return s.Type == SlotGlobal && s.Boost > 0 }); n > 1 {
			t.Fatalf("seed %d: %d boosted cards in 6 global slots; the 30%% share allows 1", seed, n)
		}
	}
}

func TestBoostCanNeverOutweighProximityAndRecency(t *testing.T) {
	// far away and ancient: proximity and recency contribute almost nothing, so the boost must too
	far := cand("far", "s1", 1999, 365, 1, 500)
	sc := DefaultParams().score(far, 2000, now)
	if sc.boostApplied > sc.base+1e-12 || sc.boostApplied > 0.01 {
		t.Fatalf("boost contributed %.4f against a base of %.4f", sc.boostApplied, sc.base)
	}
	// near and fresh: the boost is worth its full weight
	near := DefaultParams().score(cand("near", "s2", 0, 0, 1, 500), 2000, now)
	if near.boostApplied < 0.29 || near.boostApplied > 0.31 {
		t.Fatalf("full boost contribution = %.3f, want WBoost (0.3)", near.boostApplied)
	}
	// unboosted listings get no boost term
	if DefaultParams().score(cand("x", "s3", 0, 0, 0, 500), 2000, now).boostApplied != 0 {
		t.Fatal("unboosted listing received a boost")
	}
}

func TestNewListingsAreInjectedAheadOfSponsoredCards(t *testing.T) {
	org := many("o", 12)
	// established, strongly boosted listings that would otherwise take the global slots
	var sponsored []Candidate
	for i := 0; i < 15; i++ {
		sponsored = append(sponsored, cand(fmt.Sprintf("p%02d", i), fmt.Sprintf("ps%02d", i), 80, 1, 1, 900))
	}
	// three new listings (few impressions), far away: they would never rank on score alone
	fresh := []Candidate{cand("n1", "ns1", 1500, 0.1, 0, 3), cand("n2", "ns2", 1700, 0.2, 0, 40), cand("n3", "ns3", 1900, 0.3, 0, 99)}
	for seed := int64(0); seed < 25; seed++ {
		in := input(org, sponsored, seed)
		in.New = fresh
		d := Assemble(in)
		var firstGlobals []Slot
		for _, s := range d {
			if s.Type == SlotGlobal && len(firstGlobals) < 2 {
				firstGlobals = append(firstGlobals, s)
			}
		}
		for _, s := range firstGlobals {
			if !s.New || (s.ListingID != "n1" && s.ListingID != "n2" && s.ListingID != "n3") {
				t.Fatalf("seed %d: the first two global slots must hold new listings, got %v", seed, s.ListingID)
			}
		}
		if n := count(d, func(s Slot) bool { return s.New }); n > 2 {
			t.Fatalf("seed %d: %d new listings, max is 2 per deck", seed, n)
		}
	}
}

func TestNewListingsRespectTheSellerCap(t *testing.T) {
	org := many("o", 12)
	fresh := []Candidate{cand("n1", "same", 100, 0.1, 0, 1), cand("n2", "same", 110, 0.1, 0, 1), cand("n3", "same", 120, 0.1, 0, 1), cand("n4", "other", 900, 0.1, 0, 1)}
	in := input(org, nil, 7)
	in.New = fresh
	d := Assemble(in)
	if n := count(d, func(s Slot) bool { return s.SellerID == "same" && s.Type == SlotGlobal }); n > 2 {
		t.Fatalf("seller holds %d global slots", n)
	}
}

func TestShortSupplyFillsFromTheOtherPool(t *testing.T) {
	// only 2 organic listings but plenty of others: the empty organic positions are filled, typed by origin
	org := many("o", 2)
	idx := many("i", 20)
	for i := range idx {
		idx[i].Source = "indexed"
	}
	d := Assemble(input(org, idx, 3))
	if len(d) != 10 {
		t.Fatalf("deck has %d cards though supply allows 10", len(d))
	}
	// and the reverse: no global candidates beyond the organic ones
	d = Assemble(input(many("o", 9), nil, 3))
	if len(d) != 9 {
		t.Fatalf("9 listings in range must give a 9-card deck, got %d", len(d))
	}
	seen := map[string]bool{}
	for _, s := range d {
		if seen[s.ListingID] {
			t.Fatalf("%s appears twice", s.ListingID)
		}
		seen[s.ListingID] = true
	}
}

func TestTinyAndEmptyDecks(t *testing.T) {
	if d := Assemble(input(nil, nil, 1)); len(d) != 0 {
		t.Fatalf("empty supply: %d cards", len(d))
	}
	d := Assemble(input(many("o", 1), nil, 1))
	if len(d) != 1 || d[0].Position != 1 {
		t.Fatalf("one listing: %+v", d)
	}
}

func TestAssemblyIsDeterministicPerSeedAndVariesAcrossSeeds(t *testing.T) {
	in := input(many("o", 40), many("g", 40), 5)
	ids := func(d []Slot) string {
		s := ""
		for _, x := range d {
			s += x.ListingID + ","
		}
		return s
	}
	if ids(Assemble(in)) != ids(Assemble(in)) {
		t.Fatal("same seed produced different decks")
	}
	variants := map[string]bool{}
	for seed := int64(0); seed < 40; seed++ {
		in.Seed = seed
		variants[ids(Assemble(in))] = true
	}
	if len(variants) < 10 {
		t.Fatalf("only %d distinct decks over 40 seeds: organic sampling is not varying", len(variants))
	}
}

func TestNearerOrganicListingsAreFavouredButFarOnesStillAppear(t *testing.T) {
	near, far := cand("near", "s1", 100, 1, 0, 500), cand("far", "s2", 1900, 1, 0, 500)
	wins := map[string]int{}
	for seed := int64(0); seed < 3000; seed++ {
		got := sampleByProximity([]Candidate{near, far}, 1, 2000, rand.New(rand.NewSource(seed)))
		wins[got[0].ListingID]++
	}
	if wins["near"] < 2500 || wins["far"] == 0 {
		t.Fatalf("near %d / far %d out of 3000: nearer should win ~90%% of the time and the far one should still appear", wins["near"], wins["far"])
	}
}

func TestScoreRisesWithProximityAndFreshness(t *testing.T) {
	p := DefaultParams()
	a := p.score(cand("a", "s", 100, 1, 0, 500), 2000, now).score
	b := p.score(cand("b", "s", 1500, 1, 0, 500), 2000, now).score
	c := p.score(cand("c", "s", 100, 30, 0, 500), 2000, now).score
	if !(a > b) || !(a > c) {
		t.Fatalf("nearer/fresher must score higher: near-fresh=%.3f far=%.3f old=%.3f", a, b, c)
	}
	if edge := p.score(cand("e", "s", 5000, 1, 0, 500), 2000, now); edge.score < 0 {
		t.Fatal("beyond-radius candidate produced a negative score")
	}
}

// Whatever the supply looks like, these must hold.
func TestInvariantsHoldForRandomisedScenarios(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for scenario := 0; scenario < 400; scenario++ {
		nSellers := 1 + rng.Intn(12)
		mk := func(prefix string, n int) []Candidate {
			var out []Candidate
			for i := 0; i < n; i++ {
				c := cand(fmt.Sprintf("%s%03d-%d", prefix, i, scenario), fmt.Sprintf("seller-%d", rng.Intn(nSellers)),
					float64(rng.Intn(2500)), rng.Float64()*60, 0, rng.Intn(300))
				if rng.Intn(4) == 0 {
					c.Boost = rng.Float64()
				}
				if rng.Intn(5) == 0 {
					c.Source = "indexed"
				}
				out = append(out, c)
			}
			return out
		}
		org, glob, fresh := mk("o", rng.Intn(30)), mk("g", rng.Intn(40)), mk("n", rng.Intn(5))
		for i := range org {
			org[i].Source = "organic"
		}
		in := Input{Organic: org, Global: append(append([]Candidate{}, org...), glob...), New: fresh, RadiusM: 2000, Now: now, Seed: int64(scenario), Params: DefaultParams()}
		d := Assemble(in)

		universe := map[string]bool{}
		for _, c := range append(append(append([]Candidate{}, in.Organic...), in.Global...), in.New...) {
			universe[c.ListingID] = true
		}
		if len(d) > Size || len(d) > len(universe) {
			t.Fatalf("scenario %d: %d cards from %d candidates", scenario, len(d), len(universe))
		}
		seen, perSeller, boosted, news := map[string]bool{}, map[string]int{}, 0, 0
		for i, s := range d {
			if s.Position != i+1 {
				t.Fatalf("scenario %d: positions not contiguous: %d at index %d", scenario, s.Position, i)
			}
			if !universe[s.ListingID] || seen[s.ListingID] {
				t.Fatalf("scenario %d: %s is foreign or duplicated", scenario, s.ListingID)
			}
			seen[s.ListingID] = true
			if s.Type == SlotOrganic && s.Source != "organic" {
				t.Fatalf("scenario %d: organic slot holds %s", scenario, s.Source)
			}
			if s.Type == SlotGlobal {
				perSeller[s.SellerID]++
				if s.Boost > 0 {
					boosted++
				}
			}
			if s.New {
				news++
			}
			if s.BoostApplied < 0 || s.BoostApplied > in.Params.WBoost+1e-9 {
				t.Fatalf("scenario %d: boost applied %.3f out of range", scenario, s.BoostApplied)
			}
		}
		for seller, n := range perSeller {
			// slots filled from the other pool because supply ran short are exempt from the 6-slot cap
			if n > in.Params.SellerCap && len(org) >= 4 && len(universe) >= 10 {
				t.Fatalf("scenario %d: seller %s holds %d global slots", scenario, seller, n)
			}
		}
		if boosted > 1 && len(org) >= 4 && len(universe) >= 10 {
			t.Fatalf("scenario %d: %d boosted global cards", scenario, boosted)
		}
		if news > in.Params.MaxNew+4 { // global new + organic ones that happen to be new
			t.Fatalf("scenario %d: %d new-flagged cards", scenario, news)
		}
	}
}

// Spec 7.2: a listing is "new" until it has had 100 impressions: 99 is new, 100 is not.
func TestNewListingBoundaryIsExactlyOneHundredImpressions(t *testing.T) {
	p := DefaultParams()
	if !isNew(cand("a", "s", 1, 1, 0, 99), p) || isNew(cand("b", "s", 1, 1, 0, 100), p) || !isNew(cand("c", "s", 1, 1, 0, 0), p) {
		t.Fatal("new-listing boundary is wrong")
	}
	org := many("o", 12)
	in := input(org, nil, 4)
	in.New = []Candidate{cand("edge99", "e1", 1500, 1, 0, 99), cand("edge100", "e2", 1500, 1, 0, 100)}
	got := map[string]bool{}
	for _, s := range Assemble(in) {
		got[s.ListingID] = s.New
	}
	if !got["edge99"] {
		t.Fatalf("a listing with 99 impressions should be injected as new: %v", got)
	}
	if isNewFlag, in := got["edge100"]; in && isNewFlag {
		t.Fatal("a listing with 100 impressions must not be flagged new")
	}
}
