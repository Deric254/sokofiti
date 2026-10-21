// Package vision holds the image-forensics and object-consistency checks. Heavy neural models run
// out-of-process behind the Runner interface; everything here is plain, testable Go.
package vision

import (
	"math"
	"math/bits"
)

// fft computes the in-place radix-2 DFT of a. len(a) must be a power of two.
func fft(a []complex128) {
	n := len(a)
	shift := 64 - uint(bits.TrailingZeros(uint(n)))
	for i := 0; i < n; i++ {
		if j := int(bits.Reverse64(uint64(i)) >> shift); j > i {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		half := size / 2
		step := cmplxExp(-2 * math.Pi / float64(size))
		for start := 0; start < n; start += size {
			w := complex(1, 0)
			for k := 0; k < half; k++ {
				u, v := a[start+k], a[start+k+half]*w
				a[start+k], a[start+k+half] = u+v, u-v
				w *= step
			}
		}
	}
}

func cmplxExp(theta float64) complex128 { return complex(math.Cos(theta), math.Sin(theta)) }

// fft2 computes the 2D DFT of an n x n row-major matrix in place.
func fft2(m []complex128, n int) {
	for r := 0; r < n; r++ {
		fft(m[r*n : (r+1)*n])
	}
	col := make([]complex128, n)
	for c := 0; c < n; c++ {
		for r := 0; r < n; r++ {
			col[r] = m[r*n+c]
		}
		fft(col)
		for r := 0; r < n; r++ {
			m[r*n+c] = col[r]
		}
	}
}
