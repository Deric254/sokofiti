package vision

import (
	"math"
	"math/cmplx"
	"math/rand"
	"testing"
)

func naiveDFT(a []complex128) []complex128 {
	n := len(a)
	out := make([]complex128, n)
	for k := range out {
		for j, v := range a {
			out[k] += v * cmplx.Exp(complex(0, -2*math.Pi*float64(k*j)/float64(n)))
		}
	}
	return out
}

func TestFFTMatchesNaiveDFT(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{2, 8, 64} {
		in := make([]complex128, n)
		for i := range in {
			in[i] = complex(rng.NormFloat64(), rng.NormFloat64())
		}
		want := naiveDFT(in)
		got := append([]complex128(nil), in...)
		fft(got)
		for i := range got {
			if cmplx.Abs(got[i]-want[i]) > 1e-9 {
				t.Fatalf("n=%d bin %d: got %v want %v", n, i, got[i], want[i])
			}
		}
	}
}

func TestFFT2PutsASinusoidInTheRightBin(t *testing.T) {
	const n, fu, fv = 64, 5, 9
	m := make([]complex128, n*n)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			m[y*n+x] = complex(math.Cos(2*math.Pi*(fu*float64(x)+fv*float64(y))/n), 0)
		}
	}
	fft2(m, n)
	for _, bin := range [][2]int{{fu, fv}, {n - fu, n - fv}} {
		if got := cmplx.Abs(m[bin[1]*n+bin[0]]); math.Abs(got-n*n/2) > 1e-6 {
			t.Fatalf("bin %v magnitude %v, want %v", bin, got, n*n/2)
		}
	}
	var other float64
	for i, v := range m {
		if u, w := i%n, i/n; !(u == fu && w == fv) && !(u == n-fu && w == n-fv) {
			other = math.Max(other, cmplx.Abs(v))
		}
	}
	if other > 1e-6 {
		t.Fatalf("energy leaked into other bins: %v", other)
	}
}
