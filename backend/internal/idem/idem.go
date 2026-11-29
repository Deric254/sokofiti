// Package idem makes HTTP writes safe to retry.
//
// A client that sends an Idempotency-Key header gets exactly-once execution: the first request with a key
// reserves it under a UNIQUE constraint, runs, and stores its response; any replay (a lost response, a
// double tap, a client retry) returns the stored response and runs nothing. The same key with a different
// method, path or body is a client bug and is refused with 422, never silently run.
// Requests without the header behave exactly as before.
package idem

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/store"
)

const (
	Header        = "Idempotency-Key"
	MaxBody       = 16 << 20 // bodies larger than this cannot be hashed; refused when a key is sent
	staleInFlight = 2 * time.Minute
	maxStored     = 1 << 20 // responses larger than this are not stored; the key is released
)

var keyRe = regexp.MustCompile(`^[A-Za-z0-9_\-:.]{8,128}$`)

// Store is what the middleware needs (implemented by *store.Store).
type Store interface {
	ReserveIdempotency(ctx context.Context, scope, key, hash string, stale time.Duration) (store.IdemState, store.IdemResponse, error)
	FinishIdempotency(ctx context.Context, scope, key string, r store.IdemResponse) error
	ReleaseIdempotency(ctx context.Context, scope, key string)
}

// Wrap protects every state-changing request that carries an Idempotency-Key.
// clientID names who is asking, so one user's key can never replay another user's response.
func Wrap(next http.Handler, st Store, clientID func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(Header)
		if key == "" || r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if !keyRe.MatchString(key) {
			problem(w, http.StatusBadRequest, "Idempotency-Key must be 8 to 128 characters: letters, digits, - _ : .")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
		if err != nil {
			problem(w, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h := sha256.New()
		h.Write([]byte(r.Method + "\n" + r.URL.RequestURI() + "\n"))
		h.Write(body)
		hash := hex.EncodeToString(h.Sum(nil))
		scope := sha256.Sum256([]byte(clientID(r)))
		sc := hex.EncodeToString(scope[:])

		state, stored, err := st.ReserveIdempotency(r.Context(), sc, key, hash, staleInFlight)
		if err != nil {
			problem(w, http.StatusServiceUnavailable, "try again")
			return
		}
		switch state {
		case store.IdemReplay:
			if stored.ContentType != "" {
				w.Header().Set("Content-Type", stored.ContentType)
			}
			w.Header().Set("Idempotent-Replay", "true")
			w.WriteHeader(stored.Status)
			_, _ = w.Write(stored.Body)
			return
		case store.IdemInProgress:
			w.Header().Set("Retry-After", "1")
			problem(w, http.StatusConflict, "a request with this Idempotency-Key is still running")
			return
		case store.IdemMismatch:
			problem(w, http.StatusUnprocessableEntity, "this Idempotency-Key was already used for a different request")
			return
		}

		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if p := recover(); p != nil { // a panicking handler must not leave the key reserved
				st.ReleaseIdempotency(context.WithoutCancel(r.Context()), sc, key)
				panic(p)
			}
		}()
		next.ServeHTTP(rec, r)
		bg := context.WithoutCancel(r.Context())
		if rec.status >= 500 || rec.body.Len() > maxStored {
			st.ReleaseIdempotency(bg, sc, key) // transient failure: let the client retry for real
			return
		}
		if err := st.FinishIdempotency(bg, sc, key, store.IdemResponse{Status: rec.status, ContentType: w.Header().Get("Content-Type"), Body: rec.body.Bytes()}); err != nil {
			st.ReleaseIdempotency(bg, sc, key)
		}
	})
}

type recorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	body        bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status, r.wroteHeader = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
	}
	if r.body.Len() <= maxStored {
		r.body.Write(b)
	}
	return r.ResponseWriter.Write(b)
}

func problem(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"idempotency","message":"` + msg + `"}`))
}
