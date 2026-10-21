package capture

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
)

var (
	nairobi = time.FixedZone("EAT", 3*3600)
	now     = time.Date(2026, 10, 18, 12, 0, 0, 0, nairobi)
	shop    = [2]float64{-1.2186, 36.8856}
)

func claimFor(img []byte, taken time.Time) Claim {
	h := sha256.Sum256(img)
	return Claim{SensorHash: hex.EncodeToString(h[:]), ExifTime: taken, GPS: LatLng{shop[0], shop[1]}, AccuracyM: 12}
}

func wall(t time.Time) *time.Time {
	w := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	return &w
}

func TestInspectReadsExifInBothByteOrders(t *testing.T) {
	taken := now.Add(-time.Minute)
	for _, be := range []bool{false, true} {
		img := capturetest.JPEG(capturetest.Options{Taken: wall(taken), GPS: &shop, BigEndian: be})
		info, err := Inspect(img)
		if err != nil {
			t.Fatalf("be=%v: %v", be, err)
		}
		if !info.HasTaken || !info.TakenLocal.Equal(*wall(taken)) {
			t.Errorf("be=%v: taken = %v", be, info.TakenLocal)
		}
		if info.GPS == nil || DistanceM(*info.GPS, LatLng{shop[0], shop[1]}) > 1 {
			t.Errorf("be=%v: gps = %v", be, info.GPS)
		}
		if info.Width != 800 || info.Height != 600 {
			t.Errorf("dims = %dx%d", info.Width, info.Height)
		}
	}
	southWest := [2]float64{-33.9, -18.4}
	info, _ := Inspect(capturetest.JPEG(capturetest.Options{GPS: &southWest}))
	if info.GPS == nil || math.Abs(info.GPS.Lat+33.9) > 0.001 || math.Abs(info.GPS.Lng+18.4) > 0.001 {
		t.Errorf("S/W hemispheres: %v", info.GPS)
	}
}

func TestInspectRejectsNonImagesAndSurvivesGarbageExif(t *testing.T) {
	good := capturetest.JPEG(capturetest.Options{W: 64, H: 48, Taken: wall(now), GPS: &shop})
	for name, b := range map[string][]byte{"empty": nil, "text": []byte("hello world"), "png magic": {0x89, 'P', 'N', 'G', 0, 0, 0, 0},
		"truncated": good[:len(good)/2], "header only": good[:30]} {
		if _, err := Inspect(b); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Corrupt every byte of the EXIF block in turn: the parser must never panic.
	for i := 6; i < 200; i++ {
		bad := append([]byte{}, good...)
		bad[i] ^= 0xFF
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic with byte %d corrupted: %v", i, r)
				}
			}()
			_, _ = Inspect(bad)
		}()
	}
}

func TestOversizedDimensionsRejectedBeforeDecoding(t *testing.T) {
	bomb := capturetest.JPEG(capturetest.Options{W: 12100, H: 16}) // cheap to make, over the side limit
	if _, err := Inspect(bomb); err != ErrDimensions {
		t.Fatalf("got %v, want ErrDimensions", err)
	}
	h := sha256.Sum256(bomb)
	_, err := Verify(bomb, Claim{SensorHash: hex.EncodeToString(h[:])}, now, now)
	if r, ok := IsReject(err); !ok || r.Code != "image_dimensions" {
		t.Fatalf("verify: %v", err)
	}
}

func TestVerifyAcceptsGenuineFreshPhoto(t *testing.T) {
	taken := now.Add(-90 * time.Second)
	img := capturetest.JPEG(capturetest.Options{Taken: wall(taken), GPS: &shop})
	if _, err := Verify(img, claimFor(img, taken), now, now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejections(t *testing.T) {
	taken := now.Add(-time.Minute)
	issued := now.Add(-2 * time.Minute)
	fresh := func(o capturetest.Options) []byte { return capturetest.JPEG(o) }
	base := capturetest.Options{Taken: wall(taken), GPS: &shop}
	img := fresh(base)

	cases := []struct {
		name string
		img  []byte
		mut  func(c *Claim)
		now  time.Time
		want string
	}{
		{"hash of a different image", img, func(c *Claim) { c.SensorHash = claimFor(fresh(capturetest.Options{Seed: 9}), taken).SensorHash }, now, "hash_mismatch"},
		{"short hash", img, func(c *Claim) { c.SensorHash = "abc" }, now, "hash_mismatch"},
		{"not a jpeg", []byte("not an image"), func(c *Claim) { c.SensorHash = claimFor([]byte("not an image"), taken).SensorHash }, now, "not_jpeg"},
		{"too small", fresh(capturetest.Options{W: 300, H: 200, Taken: wall(taken)}), nil, now, "image_dimensions"},
		{"stale by 6 minutes", img, nil, now.Add(5 * time.Minute), "stale_photo"},
		{"claimed in the future", img, func(c *Claim) { c.ExifTime = now.Add(5 * time.Minute) }, now, "future_photo"},
		{"taken before nonce issued", img, nil, now, "predates_nonce"},
		{"no exif timestamp", fresh(capturetest.Options{GPS: &shop}), nil, now, "exif_missing"},
		{"exif disagrees with claim", img, func(c *Claim) { c.ExifTime = taken.Add(40 * time.Second) }, now, "exif_mismatch"},
		{"null island", img, func(c *Claim) { c.GPS = LatLng{} }, now, "bad_gps"},
		{"poor accuracy", img, func(c *Claim) { c.AccuracyM = 500 }, now, "gps_inaccurate"},
		{"zero accuracy", img, func(c *Claim) { c.AccuracyM = 0 }, now, "gps_inaccurate"},
		{"gps spoofed 20km from photo tag", img, func(c *Claim) { c.GPS = LatLng{-1.0, 37.0} }, now, "gps_mismatch"},
	}
	for _, c := range cases {
		claim := claimFor(c.img, taken)
		if c.mut != nil {
			c.mut(&claim)
		}
		issuedAt := issued
		if c.want == "predates_nonce" {
			issuedAt = now.Add(5 * time.Minute) // camera session started after the photo was "taken"
		}
		_, err := Verify(c.img, claim, c.now, issuedAt)
		r, ok := IsReject(err)
		if !ok || r.Code != c.want {
			t.Errorf("%s: got %v, want code %s", c.name, err, c.want)
		}
	}
}

func TestVerifyToleratesTimezonesAndSmallClockSkew(t *testing.T) {
	// A phone in New York (UTC-5) uploading to a server we model in UTC: same instant, different zones.
	ny := time.FixedZone("EST", -5*3600)
	serverNow := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	taken := serverNow.Add(-time.Minute).In(ny)
	img := capturetest.JPEG(capturetest.Options{Taken: wall(taken)})
	if _, err := Verify(img, claimFor(img, taken), serverNow, serverNow.Add(-2*time.Minute)); err != nil {
		t.Fatalf("cross-timezone: %v", err)
	}
	ahead := serverNow.Add(30 * time.Second) // device clock 30s fast is tolerated
	img2 := capturetest.JPEG(capturetest.Options{Taken: wall(ahead), Seed: 3})
	if _, err := Verify(img2, claimFor(img2, ahead), serverNow, serverNow.Add(-time.Minute)); err != nil {
		t.Fatalf("small skew: %v", err)
	}
}
