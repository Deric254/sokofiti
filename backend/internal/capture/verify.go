package capture

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

const (
	MaxImageBytes      = 8 << 20
	MinImageSide       = 640 // rejects thumbnails and tiny re-photographed crops
	MaxImageSide       = 12000
	MaxAge             = 5 * time.Minute  // spec: EXIF timestamp more than 5 minutes old is rejected
	maxFutureSkew      = 60 * time.Second // tolerated device clock error ahead of the server
	maxExifGPSDiff     = 500.0            // metres between claimed GPS and the photo's own GPS tag
	exifClaimTolerance = 10 * time.Second // shutter latency between the claimed instant and the EXIF clock
	MaxAccuracyM       = 100.0
)

// Reject is a verification failure the client caused. Code is stable for apps to branch on.
type Reject struct{ Code, Message string }

func (r *Reject) Error() string { return r.Code + ": " + r.Message }

func reject(code, format string, a ...any) *Reject { return &Reject{code, fmt.Sprintf(format, a...)} }

// IsReject reports whether err is a client-caused rejection.
func IsReject(err error) (*Reject, bool) {
	var r *Reject
	return r, errors.As(err, &r)
}

// Claim is the client's declaration about a capture. The server re-derives and cross-checks it.
type Claim struct {
	SensorHash string    // hex SHA-256 of the exact JPEG bytes
	ExifTime   time.Time // RFC 3339 with the device's UTC offset
	GPS        LatLng
	AccuracyM  float64
}

// Verify checks an image against its claim at server time now, given when its nonce was issued.
// It does not check the nonce or attestation (the caller does, in that order) and returns what
// the server itself read from the image.
func Verify(image []byte, c Claim, now, nonceIssued time.Time) (Info, error) {
	if len(image) == 0 || len(image) > MaxImageBytes {
		return Info{}, reject("image_size", "image must be between 1 byte and %d MB", MaxImageBytes>>20)
	}
	sum := sha256.Sum256(image)
	if len(c.SensorHash) != 64 || subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(lower(c.SensorHash))) != 1 {
		return Info{}, reject("hash_mismatch", "sensor_hash does not match the uploaded image")
	}
	info, err := Inspect(image)
	switch {
	case errors.Is(err, ErrDimensions):
		return Info{}, reject("image_dimensions", "image dimensions are outside the accepted range")
	case err != nil:
		return Info{}, reject("not_jpeg", "the upload must be a JPEG photo from the camera")
	case info.Width < MinImageSide && info.Height < MinImageSide:
		return Info{}, reject("image_dimensions", "image dimensions are outside the accepted range")
	}

	// Freshness: the claimed time must be recent and not in the future...
	age := now.Sub(c.ExifTime)
	switch {
	case age > MaxAge:
		return Info{}, reject("stale_photo", "photo is older than %d minutes; take a new one", int(MaxAge.Minutes()))
	case age < -maxFutureSkew:
		return Info{}, reject("future_photo", "photo timestamp is in the future; check the device clock")
	}
	// ...and must not predate the nonce the camera was opened with (cannot be a pre-existing photo).
	if c.ExifTime.Before(nonceIssued.Add(-maxFutureSkew)) {
		return Info{}, reject("predates_nonce", "photo was taken before the camera session started")
	}
	// The photo's own EXIF clock must agree with the claim (EXIF has no zone, so compare wall-clock time).
	if !info.HasTaken {
		return Info{}, reject("exif_missing", "photo has no capture timestamp")
	}
	claimLocal := time.Date(c.ExifTime.Year(), c.ExifTime.Month(), c.ExifTime.Day(), c.ExifTime.Hour(), c.ExifTime.Minute(), c.ExifTime.Second(), 0, time.UTC)
	if d := claimLocal.Sub(info.TakenLocal); d < -exifClaimTolerance || d > exifClaimTolerance {
		return Info{}, reject("exif_mismatch", "photo timestamp does not match the declared capture time")
	}

	if c.GPS.Lat < -90 || c.GPS.Lat > 90 || c.GPS.Lng < -180 || c.GPS.Lng > 180 || (c.GPS.Lat == 0 && c.GPS.Lng == 0) {
		return Info{}, reject("bad_gps", "a valid GPS position is required")
	}
	if c.AccuracyM <= 0 || c.AccuracyM > MaxAccuracyM {
		return Info{}, reject("gps_inaccurate", "GPS accuracy must be better than %d m; move to open sky or a window", int(MaxAccuracyM))
	}
	if info.GPS != nil && DistanceM(*info.GPS, c.GPS) > maxExifGPSDiff {
		return Info{}, reject("gps_mismatch", "declared position does not match the photo's own location tag")
	}
	return info, nil
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'F' {
			b[i] = c + 32
		}
	}
	return string(b)
}
