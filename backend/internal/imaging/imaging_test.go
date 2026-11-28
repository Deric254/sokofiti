package imaging

import (
	"bytes"
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/capture"
	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
)

func TestDownscaleKeepsAspectAndSkipsSmallImages(t *testing.T) {
	small := image.NewRGBA(image.Rect(0, 0, 100, 50))
	if Downscale(small, 1024) != image.Image(small) {
		t.Fatal("small image must be returned unchanged")
	}
	for _, c := range []struct{ w, h, ow, oh int }{{2000, 1500, 1024, 768}, {1500, 2000, 768, 1024}, {1100, 1100, 1024, 1024}, {3000, 60, 1024, 20}} {
		got := Downscale(image.NewRGBA(image.Rect(0, 0, c.w, c.h)), 1024).Bounds()
		if got.Dx() != c.ow || got.Dy() != c.oh {
			t.Errorf("%dx%d -> %dx%d, want %dx%d", c.w, c.h, got.Dx(), got.Dy(), c.ow, c.oh)
		}
	}
}

func TestResizeAveragesInsteadOfAliasing(t *testing.T) {
	// A 1-pixel black/white checkerboard must average to mid-grey when halved; point sampling would give black or white.
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			v := uint8(0)
			if (x+y)%2 == 0 {
				v = 255
			}
			img.Set(x, y, color.RGBA{v, v, v, 255})
		}
	}
	out := Resize(img, 32, 32)
	for _, p := range []int{0, 100, 2000, len(out.Pix) - 4} {
		if v := out.Pix[p/4*4]; v < 120 || v > 135 {
			t.Fatalf("pixel %d = %d, want ~127", p, v)
		}
	}
}

func TestReencodeStripsAllMetadata(t *testing.T) {
	gps := [2]float64{-1.2186, 36.8856}
	taken := time.Now()
	orig := capturetest.JPEG(capturetest.Options{W: 1600, H: 1200, Taken: &taken, GPS: &gps})
	if info, _ := capture.Inspect(orig); info.GPS == nil || !info.HasTaken {
		t.Fatal("fixture should carry EXIF GPS and timestamp")
	}
	out, err := ReencodeJPEG(orig, 1024, 85)
	if err != nil {
		t.Fatal(err)
	}
	info, err := capture.Inspect(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.GPS != nil || info.HasTaken || bytes.Contains(out, []byte("Exif")) {
		t.Fatal("re-encoded image still carries metadata; the shop location would leak to the LLM provider")
	}
	if info.Width != 1024 || info.Height != 768 {
		t.Fatalf("dims %dx%d", info.Width, info.Height)
	}
	if _, err := ReencodeJPEG([]byte("junk"), 1024, 85); err == nil {
		t.Fatal("junk accepted")
	}
}

func TestDownscalingAPhoneSizedImageIsFast(t *testing.T) {
	decoded := image.NewYCbCr(image.Rect(0, 0, 4000, 3000), image.YCbCrSubsampleRatio420) // 12 MP, the type jpeg.Decode returns
	start := time.Now()
	Downscale(decoded, 1024)
	budget := 400 * time.Millisecond
	if raceEnabled {
		budget *= 10 // the race detector slows tight loops several-fold
	}
	if d := time.Since(start); d > budget {
		t.Fatalf("12 MP downscale took %v (budget %v)", d, budget)
	}
}

func TestResizeHandlesEnlargingAndMixedAxes(t *testing.T) {
	solid := image.NewRGBA(image.Rect(0, 0, 40, 10))
	for i := 0; i < len(solid.Pix); i += 4 {
		solid.Pix[i], solid.Pix[i+1], solid.Pix[i+2], solid.Pix[i+3] = 200, 100, 50, 255
	}
	for _, d := range [][2]int{{80, 20}, {20, 80}, {224, 224}, {5, 5}} { // enlarge, mixed (shrink x / grow y), shrink
		out := Resize(solid, d[0], d[1])
		if out.Bounds().Dx() != d[0] || out.Bounds().Dy() != d[1] {
			t.Fatalf("size %v", out.Bounds())
		}
		for i := 0; i < len(out.Pix); i += 4 {
			if out.Pix[i] != 200 || out.Pix[i+1] != 100 || out.Pix[i+2] != 50 || out.Pix[i+3] != 255 {
				t.Fatalf("%v: output pixel %d is %v: holes in the resized image", d, i/4, out.Pix[i:i+4])
			}
		}
	}
}
