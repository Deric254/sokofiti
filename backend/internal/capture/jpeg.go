package capture

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image/jpeg"
	"math"
	"strings"
	"time"
)

// Info is what the server itself reads out of a JPEG; none of it is taken on the client's word.
type Info struct {
	Width, Height int
	// TakenLocal is EXIF DateTimeOriginal as a wall-clock time with no zone (EXIF has none).
	TakenLocal time.Time
	HasTaken   bool
	GPS        *LatLng
}

type LatLng struct{ Lat, Lng float64 }

var (
	ErrNotJPEG    = errors.New("not a valid JPEG image")
	ErrDimensions = errors.New("image dimensions out of range")
)

const maxPixels = 40_000_000 // above any phone camera preset; bounds decode memory

// Inspect validates that data is a decodable JPEG and extracts dimensions and EXIF.
func Inspect(data []byte) (Info, error) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return Info{}, ErrNotJPEG
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return Info{}, ErrNotJPEG
	}
	// Bound the work before decoding: a tiny file can declare enormous dimensions (decompression bomb).
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > MaxImageSide || cfg.Height > MaxImageSide || cfg.Width*cfg.Height > maxPixels {
		return Info{}, ErrDimensions
	}
	// Fully decode: proves the image is intact and not a crafted header on junk.
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		return Info{}, ErrNotJPEG
	}
	info := Info{Width: cfg.Width, Height: cfg.Height}
	if exif := findExif(data); exif != nil {
		parseExif(exif, &info)
	}
	return info, nil
}

// findExif returns the TIFF block of the first APP1 "Exif" segment.
func findExif(d []byte) []byte {
	for i := 2; i+4 <= len(d); {
		if d[i] != 0xFF {
			return nil
		}
		marker := d[i+1]
		if marker == 0xDA || marker == 0xD9 { // start of scan / end of image: no more metadata
			return nil
		}
		n := int(binary.BigEndian.Uint16(d[i+2 : i+4]))
		if n < 2 || i+2+n > len(d) {
			return nil
		}
		seg := d[i+4 : i+2+n]
		if marker == 0xE1 && len(seg) > 6 && string(seg[:6]) == "Exif\x00\x00" {
			return seg[6:]
		}
		i += 2 + n
	}
	return nil
}

type tiff struct {
	d  []byte
	bo binary.ByteOrder
}

func parseExif(t []byte, info *Info) {
	if len(t) < 8 {
		return
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return
	}
	r := tiff{t, bo}
	ifd0 := int(bo.Uint32(t[4:8]))
	var exifIFD, gpsIFD int
	r.walk(ifd0, func(tag uint16, typ uint16, count uint32, val int) {
		switch tag {
		case 0x8769:
			exifIFD = r.long(val, typ)
		case 0x8825:
			gpsIFD = r.long(val, typ)
		}
	})
	if exifIFD > 0 {
		r.walk(exifIFD, func(tag uint16, typ uint16, count uint32, val int) {
			if tag == 0x9003 && typ == 2 { // DateTimeOriginal
				if s := r.ascii(val, count); s != "" {
					if tm, err := time.Parse("2006:01:02 15:04:05", s); err == nil {
						info.TakenLocal, info.HasTaken = tm, true
					}
				}
			}
		})
	}
	if gpsIFD > 0 {
		var latRef, lngRef string
		var lat, lng float64
		var haveLat, haveLng bool
		r.walk(gpsIFD, func(tag uint16, typ uint16, count uint32, val int) {
			switch tag {
			case 1:
				latRef = r.ascii(val, count)
			case 3:
				lngRef = r.ascii(val, count)
			case 2:
				lat, haveLat = r.dms(val, typ, count)
			case 4:
				lng, haveLng = r.dms(val, typ, count)
			}
		})
		if haveLat && haveLng {
			if strings.HasPrefix(latRef, "S") {
				lat = -lat
			}
			if strings.HasPrefix(lngRef, "W") {
				lng = -lng
			}
			info.GPS = &LatLng{lat, lng}
		}
	}
}

// walk calls fn for each entry of the IFD at off. val is the raw 4-byte value field offset
// (the position of the value or of its pointer within the TIFF block).
func (r tiff) walk(off int, fn func(tag, typ uint16, count uint32, val int)) {
	if off < 8 || off+2 > len(r.d) {
		return
	}
	n := int(r.bo.Uint16(r.d[off:]))
	for i := 0; i < n && i < 256; i++ {
		e := off + 2 + i*12
		if e+12 > len(r.d) {
			return
		}
		fn(r.bo.Uint16(r.d[e:]), r.bo.Uint16(r.d[e+2:]), r.bo.Uint32(r.d[e+4:]), e+8)
	}
}

func (r tiff) long(valPos int, typ uint16) int {
	if typ != 4 || valPos+4 > len(r.d) {
		return 0
	}
	return int(r.bo.Uint32(r.d[valPos:]))
}

// ascii reads a string value; values over 4 bytes live at an offset stored in the value field.
func (r tiff) ascii(valPos int, count uint32) string {
	n := int(count)
	if n <= 0 || n > 64 {
		return ""
	}
	start := valPos
	if n > 4 {
		if valPos+4 > len(r.d) {
			return ""
		}
		start = int(r.bo.Uint32(r.d[valPos:]))
	}
	if start < 0 || start+n > len(r.d) {
		return ""
	}
	return strings.TrimRight(string(r.d[start:start+n]), "\x00 ")
}

// dms reads three RATIONALs (degrees, minutes, seconds) as decimal degrees.
func (r tiff) dms(valPos int, typ uint16, count uint32) (float64, bool) {
	if typ != 5 || count != 3 || valPos+4 > len(r.d) {
		return 0, false
	}
	start := int(r.bo.Uint32(r.d[valPos:]))
	if start < 0 || start+24 > len(r.d) {
		return 0, false
	}
	var parts [3]float64
	for i := range parts {
		num := float64(r.bo.Uint32(r.d[start+i*8:]))
		den := float64(r.bo.Uint32(r.d[start+i*8+4:]))
		if den == 0 {
			return 0, false
		}
		parts[i] = num / den
	}
	return parts[0] + parts[1]/60 + parts[2]/3600, true
}

// DistanceM is the great-circle distance in metres.
func DistanceM(a, b LatLng) float64 {
	const earth = 6371000.0
	rad := math.Pi / 180
	dLat, dLng := (b.Lat-a.Lat)*rad, (b.Lng-a.Lng)*rad
	h := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(a.Lat*rad)*math.Cos(b.Lat*rad)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * earth * math.Asin(math.Sqrt(h))
}
