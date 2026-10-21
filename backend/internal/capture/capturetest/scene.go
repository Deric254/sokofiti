package capturetest

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/rand"
)

// Scene returns a natural-looking photo substitute: smooth multi-octave variation, a few solid
// objects with edges, and sensor noise. It has a 1/f-like spectrum and no periodic structure.
func Scene(seed int64, w, h int) *image.RGBA {
	rng := rand.New(rand.NewSource(seed))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	type octave struct {
		gx, gy int
		grid   [][]float64
	}
	var octs []octave
	for _, g := range []int{3, 6, 12, 24} {
		o := octave{gx: g, gy: g, grid: make([][]float64, g+2)}
		for i := range o.grid {
			o.grid[i] = make([]float64, g+2)
			for j := range o.grid[i] {
				o.grid[i][j] = rng.Float64()*2 - 1
			}
		}
		octs = append(octs, o)
	}
	sample := func(o octave, x, y float64) float64 {
		fx, fy := x*float64(o.gx), y*float64(o.gy)
		ix, iy := int(fx), int(fy)
		tx, ty := fx-float64(ix), fy-float64(iy)
		tx, ty = tx*tx*(3-2*tx), ty*ty*(3-2*ty)
		a := o.grid[iy][ix]*(1-tx) + o.grid[iy][ix+1]*tx
		b := o.grid[iy+1][ix]*(1-tx) + o.grid[iy+1][ix+1]*tx
		return a*(1-ty) + b*ty
	}
	base := [3]float64{rng.Float64()*100 + 80, rng.Float64()*100 + 80, rng.Float64()*100 + 80}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			fx, fy := float64(x)/float64(w), float64(y)/float64(h)
			var v float64
			for i, o := range octs {
				v += sample(o, fx, fy) * 40 / float64(i+1)
			}
			img.Set(x, y, color.RGBA{clamp8(base[0] + v), clamp8(base[1] + v*0.9), clamp8(base[2] + v*1.1), 255})
		}
	}
	for i := 0; i < 5; i++ { // objects
		x0, y0 := rng.Intn(w*2/3), rng.Intn(h*2/3)
		ow, oh := w/8+rng.Intn(w/4), h/8+rng.Intn(h/4)
		c := color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255}
		for y := y0; y < min(y0+oh, h); y++ {
			for x := x0; x < min(x0+ow, w); x++ {
				img.Set(x, y, c)
			}
		}
	}
	for i := 0; i < len(img.Pix); i += 4 { // sensor noise
		n := rng.NormFloat64() * 3
		img.Pix[i], img.Pix[i+1], img.Pix[i+2] = clamp8(float64(img.Pix[i])+n), clamp8(float64(img.Pix[i+1])+n), clamp8(float64(img.Pix[i+2])+n)
	}
	return img
}

// ScreenRecapture simulates photographing a display: a rotated 2D pixel grid of the given pitch
// (in camera pixels) modulating brightness, plus the broad low-frequency moiré bands it produces.
func ScreenRecapture(src *image.RGBA, pitch, depth float64) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(b)
	th := 3 * math.Pi / 180
	ct, st := math.Cos(th), math.Sin(th)
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			u := float64(x)*ct + float64(y)*st
			v := -float64(x)*st + float64(y)*ct
			g := 1 - depth + depth*math.Cos(2*math.Pi*u/pitch)*math.Cos(2*math.Pi*v/pitch)
			g += 0.05 * math.Cos(2*math.Pi*(float64(x)*0.021+float64(y)*0.013))
			i := y*src.Stride + x*4
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = clamp8(float64(src.Pix[i])*g), clamp8(float64(src.Pix[i+1])*g), clamp8(float64(src.Pix[i+2])*g), 255
		}
	}
	return out
}

// Fabric returns a scene overlaid with a fine woven texture: a legitimate periodic pattern that is
// not a screen, used to measure false positives.
func Fabric(src *image.RGBA, pitch float64) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(b)
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			g := 0.88 + 0.12*math.Cos(2*math.Pi*float64(x)/pitch)
			i := y*src.Stride + x*4
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = clamp8(float64(src.Pix[i])*g), clamp8(float64(src.Pix[i+1])*g), clamp8(float64(src.Pix[i+2])*g), 255
		}
	}
	return out
}

// RoundTrip encodes img as a JPEG and decodes it again, as a real phone photo would be.
func RoundTrip(img image.Image, quality int) image.Image {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		panic(err)
	}
	out, err := jpeg.Decode(&buf)
	if err != nil {
		panic(err)
	}
	return out
}

func clamp8(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

// Stripes overlays parallel stripes at the given pitch and angle (degrees): a one-directional
// pattern such as window blinds, a striped shirt or corrugated roofing.
func Stripes(src *image.RGBA, pitch, angleDeg float64) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(b)
	th := angleDeg * math.Pi / 180
	ct, st := math.Cos(th), math.Sin(th)
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			g := 0.85 + 0.15*math.Cos(2*math.Pi*(float64(x)*ct+float64(y)*st)/pitch)
			i := y*src.Stride + x*4
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = clamp8(float64(src.Pix[i])*g), clamp8(float64(src.Pix[i+1])*g), clamp8(float64(src.Pix[i+2])*g), 255
		}
	}
	return out
}
