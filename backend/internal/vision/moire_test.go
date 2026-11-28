package vision

import (
	"context"
	"errors"
	"image"
	"math"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
)

// seeds returns how many scenes to try. The race detector adds nothing to these pure algorithm
// tests but slows image synthesis ~10x, so it gets a smaller sample.
func seeds(full int) int64 {
	if raceEnabled {
		return int64(max(full/3, 1))
	}
	return int64(full)
}

func scoreOf(img image.Image) MoireScore { return HeuristicMoire(capturetest.RoundTrip(img, 85)) }

// Thresholds below were calibrated on SYNTHETIC scenes only (see docs/VERIFICATION.md). They
// must be re-measured on real phone photos and real screen recaptures before being trusted.
func TestHeuristicSeparatesScreensFromNaturalScenes(t *testing.T) {
	for seed := int64(1); seed <= seeds(6); seed++ {
		if s := scoreOf(capturetest.Scene(seed, 1024, 768)); s.Score >= HeuristicReviewThreshold {
			t.Errorf("natural scene %d scored %.2f (>= review threshold %.2f)", seed, s.Score, HeuristicReviewThreshold)
		}
	}
	for _, c := range []struct{ pitch, depth float64 }{{3.2, 0.06}, {4.3, 0.10}, {5.1, 0.15}, {6.7, 0.08}} {
		for seed := int64(1); seed <= seeds(2); seed++ {
			if s := scoreOf(capturetest.ScreenRecapture(capturetest.Scene(seed, 1024, 768), c.pitch, c.depth)); s.Score < 0.9 {
				t.Errorf("screen pitch=%.1f depth=%.2f seed=%d scored only %.2f", c.pitch, c.depth, seed, s.Score)
			}
		}
	}
}

func TestSingleDirectionStripesAreNotTreatedAsPixelGrids(t *testing.T) {
	for _, angle := range []float64{20, 35, 70} { // hand-held photos are never axis-aligned
		for seed := int64(1); seed <= seeds(2); seed++ {
			s := scoreOf(capturetest.Stripes(capturetest.Scene(seed, 1024, 768), 6, angle))
			if s.Score >= HeuristicReviewThreshold {
				t.Errorf("stripes at %.0f° scored %.2f: 1D patterns must stay below the review threshold", angle, s.Score)
			}
		}
	}
}

func TestHeuristicHandlesSizesAndDownscaling(t *testing.T) {
	if s := HeuristicMoire(capturetest.Scene(1, 100, 80)); s.Score != 0 {
		t.Errorf("tiny image: %+v", s)
	}
	// a 2000 px wide screen photo is downscaled before analysis and must still be caught
	big := capturetest.ScreenRecapture(capturetest.Scene(2, 2000, 1500), 6.0, 0.15)
	if s := HeuristicMoire(big); s.Score < HeuristicReviewThreshold {
		t.Errorf("large screen photo scored %.2f", s.Score)
	}
	// non-square, non-power-of-two sizes
	if s := HeuristicMoire(capturetest.Scene(3, 777, 555)); math.IsNaN(s.Score) || s.Score < 0 || s.Score > 1 {
		t.Errorf("score out of range: %+v", s)
	}
}

type stubRunner struct {
	out   []float32
	shape []int
	err   error
	gotM  string
	gotS  []int
	gotN  int
}

func (s *stubRunner) Run(_ context.Context, model string, shape []int, data []float32) ([]float32, []int, error) {
	s.gotM, s.gotS, s.gotN = model, shape, len(data)
	return s.out, s.shape, s.err
}

func TestModelMoireContract(t *testing.T) {
	img := capturetest.Scene(1, 300, 200)
	cases := []struct {
		name string
		out  []float32
		want float64
	}{
		{"probability", []float32{0.83}, 0.83},
		{"probability clamped", []float32{1.7}, 1},
		{"logits favour screen", []float32{-2, 2}, 1 / (1 + math.Exp(-4))},
		{"logits favour natural", []float32{3, -1}, 1 / (1 + math.Exp(4))},
	}
	for _, c := range cases {
		r := &stubRunner{out: c.out}
		got, err := ModelMoire(context.Background(), r, img)
		if err != nil || math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%s: got %v %v want %v", c.name, got, err, c.want)
		}
		if r.gotM != "moire" || len(r.gotS) != 4 || r.gotS[2] != 224 || r.gotN != 3*224*224 {
			t.Errorf("%s: model=%s shape=%v n=%d", c.name, r.gotM, r.gotS, r.gotN)
		}
	}
	if _, err := ModelMoire(context.Background(), &stubRunner{out: []float32{1, 2, 3}}, img); err == nil {
		t.Error("3-value output accepted")
	}
	if _, err := ModelMoire(context.Background(), &stubRunner{err: ErrModelMissing}, img); !errors.Is(err, ErrModelMissing) {
		t.Errorf("missing model must surface as ErrModelMissing: %v", err)
	}
}

// Heavy JPEG compression leaves strong 8x8 (luma) and 16x16 (chroma) blocking, which is a periodic
// pattern but not a screen. A budget phone saving at low quality must not be flagged.
func TestHeavyJPEGBlockingIsNotAScreen(t *testing.T) {
	for _, q := range []int{15, 30} {
		for seed := int64(1); seed <= seeds(3); seed++ {
			img := capturetest.RoundTrip(capturetest.Scene(seed, 1024, 768), q)
			if s := HeuristicMoire(img); s.Score >= HeuristicReviewThreshold {
				t.Errorf("quality %d seed %d: blocking scored %.2f", q, seed, s.Score)
			}
		}
	}
}
