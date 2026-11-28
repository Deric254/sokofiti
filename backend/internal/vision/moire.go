package vision

import (
	"context"
	"image"
	"math"
	"math/cmplx"
	"sort"

	"github.com/dericbi/sokofiti/backend/internal/imaging"
)

const (
	moireMaxSide = 1024 // analyse at near-native resolution: screen pixel grids vanish if downscaled hard
	peakRatio    = 8.0  // a spectral peak must exceed 8x the median of its frequency ring
	peakFull     = 64.0 // ...and 64x for a full-strength score

	// HeuristicReviewThreshold is the score at or above which the heuristic sends a listing to
	// human review. Synthetic calibration: natural scenes <= 0.47, fabric-like patterns <= 0.72,
	// simulated screen recaptures 1.0.
	HeuristicReviewThreshold = 0.75
)

// MoireScore is the result of the spectral screen-recapture analysis.
type MoireScore struct {
	Score float64 `json:"score"` // 0 (natural) .. 1 (strong periodic screen pattern)
	Peaks int     `json:"peaks"` // distinct periodic peak pairs found
}

// HeuristicMoire looks for the signature of a photographed screen: strong, isolated peaks in the
// image's frequency spectrum from the display's pixel grid and the moiré beats it creates with the
// camera sensor. Natural scenes have smooth, 1/f-like spectra with no isolated peaks.
//
// It needs no training data, which is its value and its limit: it is a heuristic. Fine weaves,
// tiled floors and corrugated roofing can also produce peaks. Callers must therefore use it only
// to send a listing to human review, never to reject one. The trained classifier (MobileNetV3,
// via Runner) is the rejection authority.
func HeuristicMoire(img image.Image) MoireScore {
	img = imaging.Downscale(img, moireMaxSide)
	b := img.Bounds()
	n := 512
	for n > b.Dx() || n > b.Dy() {
		n /= 2
	}
	if n < 128 {
		return MoireScore{}
	}
	x0, y0 := b.Min.X+(b.Dx()-n)/2, b.Min.Y+(b.Dy()-n)/2

	gray := make([]float64, n*n)
	var mean float64
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			r, g, bl, _ := img.At(x0+x, y0+y).RGBA()
			v := (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(bl)) / 257
			gray[y*n+x] = v
			mean += v
		}
	}
	mean /= float64(n * n)
	m := make([]complex128, n*n)
	for y := 0; y < n; y++ {
		wy := 0.5 - 0.5*math.Cos(2*math.Pi*float64(y)/float64(n-1))
		for x := 0; x < n; x++ {
			wx := 0.5 - 0.5*math.Cos(2*math.Pi*float64(x)/float64(n-1))
			m[y*n+x] = complex((gray[y*n+x]-mean)*wx*wy, 0)
		}
	}
	fft2(m, n)
	return scorePeaks(m, n)
}

func freq(i, n int) int {
	if i < n/2 {
		return i
	}
	return i - n
}

// masked bins are ignored: DC streaks from the crop edges, and the JPEG block lattices
// which every phone photo carries and which are not a screen.
func masked(fu, fv, n int) bool {
	if abs(fu) <= 2 || abs(fv) <= 2 {
		return true
	}
	lat := n / 16 // JPEG chroma blocks (16 px) as well as luma blocks (8 px, a multiple of this lattice)
	nearLattice := func(f int) bool { d := abs(f) % lat; return d <= 2 || lat-d <= 2 }
	return nearLattice(fu) && nearLattice(fv)
}

func abs(a int) int {
	if a < 0 {
		return -a
	}
	return a
}

func scorePeaks(m []complex128, n int) MoireScore {
	rLo, rHi := n/32, n/2-1
	rings := make([][]float64, rHi+2)
	mag := make([]float64, n*n)
	for v := 0; v < n; v++ {
		for u := 0; u < n; u++ {
			mag[v*n+u] = cmplx.Abs(m[v*n+u])
			fu, fv := freq(u, n), freq(v, n)
			r := int(math.Round(math.Hypot(float64(fu), float64(fv))))
			if r >= rLo && r <= rHi && !masked(fu, fv, n) {
				rings[r] = append(rings[r], mag[v*n+u])
			}
		}
	}
	med := make([]float64, len(rings))
	for r, ring := range rings {
		if len(ring) > 0 {
			sort.Float64s(ring)
			med[r] = ring[len(ring)/2]
		}
	}
	var found []spectralPeak
	for v := 0; v < n; v++ {
		for u := 0; u < n; u++ {
			fu, fv := freq(u, n), freq(v, n)
			if fv < 0 || (fv == 0 && fu < 0) { // conjugate-symmetric half: count each pair once
				continue
			}
			r := int(math.Round(math.Hypot(float64(fu), float64(fv))))
			if r < rLo || r > rHi || masked(fu, fv, n) || med[r] == 0 {
				continue
			}
			c := mag[v*n+u]
			if c/med[r] < peakRatio || !localMax(mag, n, u, v) {
				continue
			}
			a := math.Atan2(float64(fv), float64(fu))
			if a < 0 {
				a += math.Pi
			}
			found = append(found, spectralPeak{c / med[r], a})
		}
	}
	if len(found) == 0 {
		return MoireScore{}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ratio > found[j].ratio })
	score := math.Min(1, math.Max(0, (math.Log2(found[0].ratio)-math.Log2(peakRatio))/(math.Log2(peakFull)-math.Log2(peakRatio))))
	// A pixel grid has structure in at least two directions. Stripes (blinds, a striped shirt,
	// corrugated roofing) put all their peaks, and harmonics, on one line through the origin.
	// Only peaks comparable in strength to the strongest count: weak ones are scene clutter.
	top := found[:1]
	for _, p := range found[1:min(len(found), 8)] {
		if p.ratio >= 0.4*found[0].ratio {
			top = append(top, p)
		}
	}
	if angularSpread(top[0].angle, top) < 8*math.Pi/180 {
		score *= 0.4
	}
	return MoireScore{Score: score, Peaks: len(found)}
}

// spectralPeak is an isolated frequency-domain peak: its strength relative to the local
// background, and the direction of its frequency vector folded to [0, pi).
type spectralPeak struct{ ratio, angle float64 }

// angularSpread is the largest angular distance (mod pi) between ref and any of the peaks.
func angularSpread(ref float64, ps []spectralPeak) float64 {
	var widest float64
	for _, p := range ps {
		d := math.Abs(p.angle - ref)
		d = math.Min(d, math.Pi-d)
		widest = math.Max(widest, d)
	}
	return widest
}

func localMax(mag []float64, n, u, v int) bool {
	c := mag[v*n+u]
	for dv := -1; dv <= 1; dv++ {
		for du := -1; du <= 1; du++ {
			if (du != 0 || dv != 0) && mag[((v+dv+n)%n)*n+(u+du+n)%n] > c {
				return false
			}
		}
	}
	return true
}

// ModelMoire runs the trained screen-recapture classifier through the Runner.
// Contract: input [1,3,224,224] float32 (RGB, ImageNet mean/std); output one value
// (screen probability) or two (logits, [natural, screen]).
func ModelMoire(ctx context.Context, r Runner, img image.Image) (float64, error) {
	data := ToTensor(imaging.Resize(img, 224, 224), 224, 224, [3]float32{0.485, 0.456, 0.406}, [3]float32{0.229, 0.224, 0.225})
	out, _, err := r.Run(ctx, "moire", []int{1, 3, 224, 224}, data)
	if err != nil {
		return 0, err
	}
	switch len(out) {
	case 1:
		return clamp01(float64(out[0])), nil
	case 2:
		a, b := float64(out[0]), float64(out[1])
		mx := math.Max(a, b)
		ea, eb := math.Exp(a-mx), math.Exp(b-mx)
		return eb / (ea + eb), nil
	}
	return 0, errBadOutput
}

func clamp01(v float64) float64 { return math.Min(1, math.Max(0, v)) }
