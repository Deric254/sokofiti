// Package capturetest builds realistic JPEG fixtures. It is test support, never imported by services.
package capturetest

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"time"
)

type Options struct {
	W, H      int
	Taken     *time.Time // EXIF DateTimeOriginal wall-clock (zone ignored, like real EXIF); nil omits it
	GPS       *[2]float64
	BigEndian bool
	Seed      int  // varies pixels so each fixture has a unique hash
	Scene     bool // use a natural-looking scene instead of a gradient
	Screen    bool // simulate photographing a display (implies Scene)
}

// JPEG returns an encoded photo-like image with EXIF metadata per opts.
func JPEG(o Options) []byte {
	if o.W == 0 {
		o.W, o.H = 800, 600
	}
	img := image.NewRGBA(image.Rect(0, 0, o.W, o.H))
	if o.Scene || o.Screen {
		img = Scene(int64(o.Seed)+1, o.W, o.H)
		if o.Screen {
			img = ScreenRecapture(img, 4.3, 0.12)
		}
	}
	for y := 0; y < o.H && !(o.Scene || o.Screen); y++ {
		for x := 0; x < o.W; x++ {
			img.Set(x, y, color.RGBA{uint8((x + o.Seed*7) % 256), uint8((y*2 + o.Seed*13) % 256), uint8((x + y + o.Seed) % 256), 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		panic(err)
	}
	raw := buf.Bytes()
	if o.Taken == nil && o.GPS == nil {
		return raw
	}
	seg := exifSegment(o)
	out := append([]byte{}, raw[:2]...) // SOI
	out = append(out, 0xFF, 0xE1)
	out = binary.BigEndian.AppendUint16(out, uint16(len(seg)+2))
	out = append(out, seg...)
	return append(out, raw[2:]...)
}

func exifSegment(o Options) []byte {
	var bo interface {
		binary.ByteOrder
		binary.AppendByteOrder
	} = binary.LittleEndian
	order := "II"
	if o.BigEndian {
		bo, order = binary.BigEndian, "MM"
	}
	t := []byte(order)
	t = bo.AppendUint16(t, 42)
	t = bo.AppendUint32(t, 8)

	type entry struct {
		tag, typ uint16
		count    uint32
		val      uint32
		inline   []byte
	}
	put := func(e entry) {
		t = bo.AppendUint16(t, e.tag)
		t = bo.AppendUint16(t, e.typ)
		t = bo.AppendUint32(t, e.count)
		if e.inline != nil {
			v := append(append([]byte{}, e.inline...), 0, 0, 0, 0)
			t = append(t, v[:4]...)
		} else {
			t = bo.AppendUint32(t, e.val)
		}
	}
	// IFD0 at 8: [exif ptr][gps ptr?]
	n := 0
	if o.Taken != nil {
		n++
	}
	if o.GPS != nil {
		n++
	}
	ifd0Size := 2 + n*12 + 4
	exifOff := 8 + ifd0Size
	exifSize := 0
	if o.Taken != nil {
		exifSize = 2 + 12 + 4 + 20 // one entry, next-IFD, 20-byte datetime string
	}
	gpsOff := exifOff + exifSize

	t = bo.AppendUint16(t, uint16(n))
	if o.Taken != nil {
		put(entry{tag: 0x8769, typ: 4, count: 1, val: uint32(exifOff)})
	}
	if o.GPS != nil {
		put(entry{tag: 0x8825, typ: 4, count: 1, val: uint32(gpsOff)})
	}
	t = bo.AppendUint32(t, 0)

	if o.Taken != nil {
		t = bo.AppendUint16(t, 1)
		put(entry{tag: 0x9003, typ: 2, count: 20, val: uint32(exifOff + 2 + 12 + 4)})
		t = bo.AppendUint32(t, 0)
		t = append(t, []byte(o.Taken.Format("2006:01:02 15:04:05")+"\x00")...)
	}
	if o.GPS != nil {
		lat, lng := o.GPS[0], o.GPS[1]
		latRef, lngRef := "N", "E"
		if lat < 0 {
			latRef, lat = "S", -lat
		}
		if lng < 0 {
			lngRef, lng = "W", -lng
		}
		ratOff := gpsOff + 2 + 4*12 + 4
		t = bo.AppendUint16(t, 4)
		put(entry{tag: 1, typ: 2, count: 2, inline: []byte(latRef + "\x00")})
		put(entry{tag: 2, typ: 5, count: 3, val: uint32(ratOff)})
		put(entry{tag: 3, typ: 2, count: 2, inline: []byte(lngRef + "\x00")})
		put(entry{tag: 4, typ: 5, count: 3, val: uint32(ratOff + 24)})
		t = bo.AppendUint32(t, 0)
		for _, v := range []float64{lat, lng} {
			deg := math.Floor(v)
			min := math.Floor((v - deg) * 60)
			sec := ((v-deg)*60 - min) * 60
			for _, r := range [][2]uint32{{uint32(deg), 1}, {uint32(min), 1}, {uint32(math.Round(sec * 10000)), 10000}} {
				t = bo.AppendUint32(t, r[0])
				t = bo.AppendUint32(t, r[1])
			}
		}
	}
	return append([]byte("Exif\x00\x00"), t...)
}
