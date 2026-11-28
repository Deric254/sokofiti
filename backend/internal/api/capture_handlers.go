package api

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/attest"
	"github.com/dericbi/sokofiti/backend/internal/capture"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

const (
	maxFieldBytes  = 4 << 10
	maxTokenBytes  = 16 << 10
	uploadBodySize = capture.MaxImageBytes + 64<<10
)

// requireSeller loads the caller's shop and writes the error response if there is none or it is suspended.
func (s *Server) requireSeller(w http.ResponseWriter, r *http.Request, p principal) (sellerID string, ok bool) {
	sel, err := s.Store.SellerByUser(r.Context(), p.UserID)
	switch {
	case errors.Is(err, materialize.ErrNotFound):
		writeErr(w, http.StatusForbidden, "forbidden", "register a shop before uploading items")
	case err != nil:
		s.Log.Error("seller lookup", "err", err)
		internalErr(w)
	case sel.Status == "suspended":
		writeErr(w, http.StatusForbidden, "forbidden", "this shop is suspended")
	default:
		return sel.ID, true
	}
	return "", false
}

// POST /v1/capture/nonce — the camera may open only after this returns.
func (s *Server) captureNonce(w http.ResponseWriter, r *http.Request, p principal) {
	if _, ok := s.requireSeller(w, r, p); !ok {
		return
	}
	if allowed, retry, err := s.Limiter.Allow(r.Context(), "nonce:"+p.UserID, 30, 10*time.Minute); err != nil {
		unavailable(w, "temporarily unavailable")
		return
	} else if !allowed {
		rateLimited(w, retry)
		return
	}
	nonce, expires, err := s.Nonces.Issue(r.Context(), p.UserID)
	if err != nil {
		s.Log.Error("issue nonce", "err", err)
		unavailable(w, "temporarily unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"nonce": nonce, "expires_at": expires.UTC().Format(time.RFC3339)})
}

type uploadForm struct {
	Nonce, AttestationToken, SensorHash string
	ExifTime                            time.Time
	Lat, Lng, AccuracyM                 float64
	Image                               []byte
}

// readUploadForm streams the multipart body (no temp files), enforcing a size cap per part and
// accepting only the known fields, each at most once.
func readUploadForm(w http.ResponseWriter, r *http.Request) (uploadForm, *apiError) {
	var f uploadForm
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return f, &apiError{"unsupported_media_type", "content-type must be multipart/form-data"}
	}
	mr := multipart.NewReader(http.MaxBytesReader(w, r.Body, uploadBodySize), params["boundary"])
	seen := map[string]bool{}
	text := map[string]string{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				return f, &apiError{"too_large", "upload too large"}
			}
			return f, &apiError{"bad_request", "malformed multipart body"}
		}
		name := part.FormName()
		if seen[name] {
			return f, &apiError{"bad_request", "duplicate field " + name}
		}
		seen[name] = true
		limit := int64(maxFieldBytes)
		switch name {
		case "image":
			limit = capture.MaxImageBytes
		case "attestation_token":
			limit = maxTokenBytes
		case "nonce", "sensor_hash", "exif_timestamp", "lat", "lng", "accuracy_m":
		default:
			return f, &apiError{"bad_request", "unknown field " + name}
		}
		b, err := io.ReadAll(io.LimitReader(part, limit+1))
		if err != nil {
			return f, &apiError{"bad_request", "malformed multipart body"}
		}
		if int64(len(b)) > limit {
			return f, &apiError{"too_large", name + " is too large"}
		}
		if name == "image" {
			f.Image = b
		} else {
			text[name] = string(b)
		}
	}
	for _, k := range []string{"image", "nonce", "attestation_token", "sensor_hash", "exif_timestamp", "lat", "lng", "accuracy_m"} {
		if !seen[k] {
			return f, &apiError{"bad_request", "missing field " + k}
		}
	}
	f.Nonce, f.AttestationToken, f.SensorHash = text["nonce"], text["attestation_token"], text["sensor_hash"]
	if f.ExifTime, err = time.Parse(time.RFC3339, text["exif_timestamp"]); err != nil {
		return f, &apiError{"bad_request", "exif_timestamp must be RFC 3339 with a UTC offset"}
	}
	for field, dst := range map[string]*float64{"lat": &f.Lat, "lng": &f.Lng, "accuracy_m": &f.AccuracyM} {
		v, err := strconv.ParseFloat(text[field], 64)
		if err != nil || v != v || v > 1e9 || v < -1e9 {
			return f, &apiError{"bad_request", field + " must be a number"}
		}
		*dst = v
	}
	return f, nil
}

// POST /v1/listings/upload — runs the live-camera gate. Every failure after the nonce check burns
// the nonce, so the app must request a fresh one and retake the photo.
func (s *Server) uploadCapture(w http.ResponseWriter, r *http.Request, p principal) {
	sellerID, ok := s.requireSeller(w, r, p)
	if !ok {
		return
	}
	if allowed, retry, err := s.Limiter.Allow(r.Context(), "upload:"+p.UserID, 20, 10*time.Minute); err != nil {
		unavailable(w, "temporarily unavailable")
		return
	} else if !allowed {
		rateLimited(w, retry)
		return
	}
	form, perr := readUploadForm(w, r)
	if perr != nil {
		status := http.StatusBadRequest
		switch perr.Code {
		case "too_large":
			status = http.StatusRequestEntityTooLarge
		case "unsupported_media_type":
			status = http.StatusUnsupportedMediaType
		}
		writeErr(w, status, perr.Code, perr.Message)
		return
	}

	// 1. Nonce: the camera session must have been opened by this user, once, in the last 5 minutes.
	issued, err := s.Nonces.Consume(r.Context(), form.Nonce, p.UserID)
	if errors.Is(err, capture.ErrBadNonce) {
		writeErr(w, http.StatusForbidden, "invalid_nonce", "the camera session is invalid or expired; request a new nonce")
		return
	}
	if err != nil {
		s.Log.Error("consume nonce", "err", err)
		unavailable(w, "temporarily unavailable")
		return
	}

	// 2. The image itself: hash, JPEG integrity, freshness, EXIF and GPS consistency.
	now := s.Now()
	info, err := capture.Verify(form.Image, capture.Claim{SensorHash: form.SensorHash, ExifTime: form.ExifTime,
		GPS: capture.LatLng{Lat: form.Lat, Lng: form.Lng}, AccuracyM: form.AccuracyM}, now, issued)
	if rej, isRej := capture.IsReject(err); isRej {
		writeErr(w, http.StatusUnprocessableEntity, rej.Code, rej.Message+"; request a new nonce and retake the photo")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	hash := form.SensorHash
	if dup, err := s.Store.CaptureHashExists(r.Context(), hash); err != nil {
		internalErr(w)
		return
	} else if dup {
		writeErr(w, http.StatusConflict, "duplicate_image", "this photo has already been used")
		return
	}

	// 3. Device attestation, bound to this exact nonce and image so it cannot be replayed.
	verdict, err := s.Attest.Verify(r.Context(), form.AttestationToken, attest.Binding(form.Nonce, hash))
	if errors.Is(err, attest.ErrRejected) {
		writeErr(w, http.StatusForbidden, "attestation_failed", "this device or app could not be verified")
		return
	}
	if err != nil {
		s.Log.Error("attestation", "err", err)
		unavailable(w, "device verification is temporarily unavailable; try again shortly")
		return
	}

	// 4. Persist: image first (an orphan blob is harmless), then the event that makes it real.
	captureID := event.NewUUID()
	key := fmt.Sprintf("captures/%s/%s.jpg", sellerID, captureID)
	if err := s.Blobs.Put(r.Context(), key, "image/jpeg", form.Image); err != nil {
		s.Log.Error("store image", "err", err)
		unavailable(w, "could not store the photo; try again shortly")
		return
	}
	proof := map[string]any{
		"nonce_issued_at": issued.UTC().Format(time.RFC3339),
		"attestation":     verdict,
		"exif":            map[string]any{"taken_local": info.TakenLocal.Format("2006-01-02T15:04:05"), "has_gps": info.GPS != nil},
		"verification":    map[string]any{}, // moiré score and object-consistency land here in Week 4
	}
	id, err := s.Emitter.Emit(r.Context(), "capture.accepted", s.actor(p, "seller"), event.Subject{ID: captureID, Type: "capture"},
		map[string]any{"seller_id": sellerID, "image_key": key, "content_type": "image/jpeg", "bytes": len(form.Image),
			"width": info.Width, "height": info.Height, "sensor_hash": hash, "nonce": form.Nonce,
			"exif_at": form.ExifTime.UTC().Format(time.RFC3339), "lat": form.Lat, "lng": form.Lng,
			"accuracy_m": form.AccuracyM, "proof": proof},
		event.WithGeo(event.Geo{Lat: form.Lat, Lng: form.Lng}),
		event.WithProof(event.Proof{DeviceAttestation: verdict.TokenSHA256, CameraNonce: form.Nonce, SensorHash: hash}))
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not record the photo; try again shortly")
		return
	}
	if !s.Store.WaitApplied(r.Context(), id, applyTimeout) {
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "pending", "capture_id": captureID})
		return
	}
	c, err := s.Store.CaptureByID(r.Context(), captureID, p.UserID)
	if err != nil {
		// Accepted but parked: a unique-constraint race with another upload of the same photo.
		writeErr(w, http.StatusConflict, "duplicate_image", "this photo has already been used")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"capture": c})
}
