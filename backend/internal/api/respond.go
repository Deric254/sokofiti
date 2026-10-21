package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: msg}})
}

func badRequest(w http.ResponseWriter, msg string)   { writeErr(w, 400, "bad_request", msg) }
func unauthorized(w http.ResponseWriter, msg string) { writeErr(w, 401, "unauthorized", msg) }
func notFound(w http.ResponseWriter, msg string)     { writeErr(w, 404, "not_found", msg) }
func conflict(w http.ResponseWriter, msg string)     { writeErr(w, 409, "conflict", msg) }
func internalErr(w http.ResponseWriter)              { writeErr(w, 500, "internal", "something went wrong") }
func unavailable(w http.ResponseWriter, msg string)  { writeErr(w, 503, "unavailable", msg) }

func rateLimited(w http.ResponseWriter, retryAfter time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
	writeErr(w, 429, "rate_limited", "too many requests; try again later")
}

// decode reads exactly one strict JSON object from the request body.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeErr(w, 415, "unsupported_media_type", "content-type must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, 413, "too_large", "request body too large")
		} else {
			badRequest(w, "invalid JSON body")
		}
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		badRequest(w, "invalid JSON body")
		return false
	}
	return true
}

// cleanText trims s and checks it has 1..max characters and no control characters.
func cleanText(s string, max int) (string, bool) {
	s = strings.TrimSpace(s)
	n := utf8.RuneCountInString(s)
	if n < 1 || n > max {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return s, true
}
