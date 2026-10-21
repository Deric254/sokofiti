// Package imaging has the small pixel operations the vision pipeline needs, with no dependencies.
package imaging

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
)

// Downscale shrinks img so its longest side is at most maxSide, averaging source pixels (area
// filter, so no aliasing). Images already small enough are returned unchanged.
func Downscale(img image.Image, maxSide int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxSide && h <= maxSide {
		return img
	}
	ow, oh := maxSide, maxSide*h/w
	if h > w {
		ow, oh = maxSide*w/h, maxSide
	}
	return Resize(img, max(ow, 1), max(oh, 1))
}

// Resize scales img to ow x oh by averaging the source pixels that fall in each output pixel
// (area filter). It is a single pass over the source, so cost is proportional to source size.
// JPEG-decoded images (YCbCr) are averaged in YCbCr and converted once per output pixel, which
// is equivalent for a linear filter and much cheaper than converting every source pixel.
func Resize(img image.Image, ow, oh int) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if ow > w || oh > h {
		return resizeNearest(img, ow, oh) // the area filter needs every output pixel covered by >= 1 source pixel
	}
	xmap := make([]int, w)
	for x := range xmap {
		xmap[x] = x * ow / w
	}
	sum := make([][3]uint32, ow*oh)
	cnt := make([]uint32, ow*oh)
	if yc, ok := img.(*image.YCbCr); ok {
		for y := 0; y < h; y++ {
			row := (y * oh / h) * ow
			yo := yc.YOffset(b.Min.X, b.Min.Y+y)
			for x := 0; x < w; x++ {
				co := yc.COffset(b.Min.X+x, b.Min.Y+y)
				i := row + xmap[x]
				sum[i][0] += uint32(yc.Y[yo+x])
				sum[i][1] += uint32(yc.Cb[co])
				sum[i][2] += uint32(yc.Cr[co])
				cnt[i]++
			}
		}
	} else {
		for y := 0; y < h; y++ {
			row := (y * oh / h) * ow
			for x := 0; x < w; x++ {
				r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
				i := row + xmap[x]
				sum[i][0] += r >> 8
				sum[i][1] += g >> 8
				sum[i][2] += bl >> 8
				cnt[i]++
			}
		}
	}
	_, isYCbCr := img.(*image.YCbCr)
	out := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for i := range sum {
		if cnt[i] == 0 {
			continue
		}
		a, c1, c2 := uint8(sum[i][0]/cnt[i]), uint8(sum[i][1]/cnt[i]), uint8(sum[i][2]/cnt[i])
		if isYCbCr {
			a, c1, c2 = color.YCbCrToRGB(a, c1, c2)
		}
		o := i * 4
		out.Pix[o], out.Pix[o+1], out.Pix[o+2], out.Pix[o+3] = a, c1, c2, 255
	}
	return out
}

// resizeNearest handles any scale, including enlarging, by sampling the nearest source pixel.
func resizeNearest(img image.Image, ow, oh int) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for y := 0; y < oh; y++ {
		sy := b.Min.Y + y*h/oh
		for x := 0; x < ow; x++ {
			r, g, bl, _ := img.At(b.Min.X+x*w/ow, sy).RGBA()
			o := (y*ow + x) * 4
			out.Pix[o], out.Pix[o+1], out.Pix[o+2], out.Pix[o+3] = uint8(r>>8), uint8(g>>8), uint8(bl>>8), 255
		}
	}
	return out
}

// ReencodeJPEG decodes data and writes a fresh JPEG, longest side <= maxSide. The output carries
// no EXIF, GPS or other metadata, so it is safe to send to third parties.
func ReencodeJPEG(data []byte, maxSide, quality int) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, Downscale(img, maxSide), &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
