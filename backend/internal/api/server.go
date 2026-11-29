// Package api is the public HTTP API: authentication, users and sellers.
// Writes are events appended to the log; reads come from the derived state.
package api

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/attest"
	"github.com/dericbi/sokofiti/backend/internal/auth"
	"github.com/dericbi/sokofiti/backend/internal/blob"
	"github.com/dericbi/sokofiti/backend/internal/capture"
	"github.com/dericbi/sokofiti/backend/internal/embed"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/enrich"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/idem"
	"github.com/dericbi/sokofiti/backend/internal/listing"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

const (
	termsVersion = "2026-10"
	// privacyVersion identifies the privacy-policy text the buyer agreed to when unlocking a discount.
	privacyVersion = "2026-10"
	requestBudget  = 10 * time.Second
)

type Server struct {
	Store    *store.Store
	Redis    *redis.Client
	Tokens   *auth.Tokens
	Sessions *auth.Sessions
	OTP      *auth.OTP
	Limiter  *auth.Limiter
	Emitter  *emit.Emitter
	Nonces   *capture.Nonces
	Attest   attest.Verifier
	Blobs    blob.Store
	Listings listing.Config
	// Embedder and Parser are optional. Without an Embedder search uses text matching only; without a
	// Parser it searches the raw query. Both are skipped, never fatal, when a provider is down.
	Embedder embed.Embedder
	Parser   enrich.Completer
	// Pay is nil unless M-Pesa is configured; top-ups and shop activation then answer 503.
	Pay PaymentGateway
	// CallbackSecret is the secret path segment of the M-Pesa callback URL; empty disables the callback.
	CallbackSecret string
	// InternalToken guards the internal wallet routes (lock, capture, release); empty disables them.
	InternalToken string
	// ActivationFeeCents is the one-off shop activation fee; LeadFeeCents the default lead fee a lock holds.
	ActivationFeeCents, LeadFeeCents int64
	Now                              func() time.Time
	Log                              *slog.Logger
	// TrustIPHeader names a header set by a trusted proxy (e.g. "CF-Connecting-IP").
	// Leave empty unless the service is reachable only through that proxy.
	TrustIPHeader string
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("GET /readyz", s.ready)

	mux.HandleFunc("POST /v1/auth/otp", s.limitIP("otp", 10, time.Minute, s.requestOTP))
	mux.HandleFunc("POST /v1/auth/signup", s.limitIP("signup", 20, time.Minute, s.signup))
	mux.HandleFunc("POST /v1/auth/login", s.limitIP("login", 20, time.Minute, s.login))
	mux.HandleFunc("POST /v1/auth/refresh", s.limitIP("refresh", 60, time.Minute, s.refresh))
	mux.HandleFunc("POST /v1/auth/logout", s.authed(s.logout))
	mux.HandleFunc("GET /v1/auth/me", s.authed(s.me))

	mux.HandleFunc("GET /v1/users/me", s.authed(s.getUser))
	mux.HandleFunc("PATCH /v1/users/me", s.authed(s.patchUser))
	mux.HandleFunc("DELETE /v1/users/me", s.authed(s.deleteUser))
	mux.HandleFunc("POST /v1/users/me/consent", s.authed(s.setConsent))

	mux.HandleFunc("POST /v1/sellers/register", s.authed(s.registerSeller))
	mux.HandleFunc("GET /v1/sellers/me", s.authed(s.getSeller))
	mux.HandleFunc("PATCH /v1/sellers/me", s.authed(s.patchSeller))

	mux.HandleFunc("POST /v1/capture/nonce", s.authed(s.captureNonce))
	mux.HandleFunc("POST /v1/listings/upload", s.authed(s.uploadCapture))
	mux.HandleFunc("GET /v1/captures/{id}", s.authed(s.getCapture))

	mux.HandleFunc("POST /v1/listings", s.authed(s.createListing))
	mux.HandleFunc("GET /v1/listings/{id}", s.authed(s.getListing))
	mux.HandleFunc("PATCH /v1/listings/{id}", s.authed(s.patchListing))
	mux.HandleFunc("DELETE /v1/listings/{id}", s.authed(s.deleteListing))
	mux.HandleFunc("POST /v1/listings/{id}/publish", s.authed(s.publishListing))
	mux.HandleFunc("POST /v1/listings/{id}/sold", s.authed(s.soldListing))
	mux.HandleFunc("POST /v1/listings/{id}/renew", s.authed(s.renewListing))
	mux.HandleFunc("GET /v1/listings/{id}/image", s.listingImage)
	mux.HandleFunc("GET /v1/sellers/me/listings", s.authed(s.myListings))

	mux.HandleFunc("GET /v1/deck", s.authed(s.getDeck))
	mux.HandleFunc("POST /v1/swipe", s.authed(s.swipe))
	mux.HandleFunc("GET /v1/me/interested", s.authed(s.interested))

	mux.HandleFunc("POST /v1/discount/unlock", s.authed(s.unlockDiscount))

	mux.HandleFunc("GET /v1/wallet/balance", s.authed(s.walletBalance))
	mux.HandleFunc("GET /v1/wallet/ledger", s.authed(s.walletLedger))
	mux.HandleFunc("POST /v1/wallet/topup", s.authed(s.walletTopup))
	mux.HandleFunc("POST /v1/sellers/me/activate", s.authed(s.activateSeller))
	mux.HandleFunc("GET /v1/payments/{id}", s.authed(s.getPayment))
	mux.HandleFunc("POST /v1/payments/mpesa/callback/{token}", s.mpesaCallback)
	mux.HandleFunc("POST /v1/wallet/lock", s.internal(s.walletLockFee))

	mux.HandleFunc("GET /v1/insights/gaps", s.internal(s.insightsGaps))
	mux.HandleFunc("GET /v1/insights/gaps/history", s.internal(s.insightsGapHistory))
	mux.HandleFunc("GET /v1/insights/alerts", s.internal(s.insightsAlerts))
	mux.HandleFunc("GET /v1/insights/deficit", s.internal(s.insightsDeficit))

	mux.HandleFunc("PUT /v1/listings/{id}/stock", s.authed(s.setListingStock))
	mux.HandleFunc("GET /v1/sales", s.authed(s.listSales))
	mux.HandleFunc("POST /v1/sales/{id}/assign", s.authed(s.assignSale))
	mux.HandleFunc("GET /v1/invoices", s.authed(s.listInvoices))
	mux.HandleFunc("GET /v1/invoices/{id}", s.authed(s.getInvoice))
	mux.HandleFunc("POST /v1/invoices/{id}/retry", s.authed(s.retryInvoice))
	mux.HandleFunc("POST /v1/payments/mpesa/c2b/{token}/validation", s.c2bValidation)
	mux.HandleFunc("POST /v1/payments/mpesa/c2b/{token}/confirmation", s.c2bConfirmation)
	mux.HandleFunc("POST /v1/wallet/capture", s.internal(s.walletCapture))
	mux.HandleFunc("POST /v1/wallet/release", s.internal(s.walletRelease))
	mux.HandleFunc("POST /v1/search", s.authed(s.search))
	mux.HandleFunc("GET /v1/search/suggestions", s.authed(s.searchSuggestions))
	mux.HandleFunc("GET /v1/search/history", s.authed(s.searchHistory))
	mux.HandleFunc("GET /v1/listings/{id}/similar", s.authed(s.similarListings))
	mux.HandleFunc("GET /v1/listings/{id}/also-viewed", s.authed(s.alsoViewed))

	// Idempotency-Key makes any write safe to retry: first request runs, replays return its stored response.
	// Scope is the bearer token (or the client IP before login), so one caller's key never replays another's.
	scoped := idem.Wrap(mux, s.Store, func(r *http.Request) string {
		if a := r.Header.Get("Authorization"); a != "" {
			return "auth:" + a
		}
		return "ip:" + s.clientIP(r)
	})
	return s.recoverer(s.base(scoped))
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DB.PingContext(r.Context()); err != nil {
		unavailable(w, "database unavailable")
		return
	}
	if err := s.Redis.Ping(r.Context()).Err(); err != nil {
		unavailable(w, "cache unavailable")
		return
	}
	w.WriteHeader(200)
}

// --- middleware ---------------------------------------------------------------------------

type ctxKey int

const (
	keyRequestID ctxKey = iota
	keyUser
)

type principal struct{ UserID, SessionID string }

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.Log.Error("panic", "panic", v, "stack", string(debug.Stack()))
				internalErr(w)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(c int) { w.status = c; w.ResponseWriter.WriteHeader(c) }

// base adds request id, security headers, a request deadline, and an access log line.
func (s *Server) base(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rid := r.Header.Get("X-Request-Id")
		if len(rid) < 8 || len(rid) > 64 || strings.ContainsAny(rid, " \r\n\"") {
			rid = event.NewUUID()
		}
		h := w.Header()
		h.Set("X-Request-Id", rid)
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")

		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), keyRequestID, rid), requestBudget)
		defer cancel()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r.WithContext(ctx))
		if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			s.Log.Info("request", "id", rid, "method", r.Method, "path", r.URL.Path, "status", sw.status,
				"ms", time.Since(start).Milliseconds())
		}
	})
}

func (s *Server) clientIP(r *http.Request) string {
	if s.TrustIPHeader != "" {
		if v := strings.TrimSpace(r.Header.Get(s.TrustIPHeader)); v != "" {
			return v
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limitIP rate-limits per client IP and fails closed if the limiter is unavailable.
func (s *Server) limitIP(name string, limit int64, window time.Duration, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, retry, err := s.Limiter.Allow(r.Context(), name+":"+s.clientIP(r), limit, window)
		if err != nil {
			s.Log.Error("rate limiter", "err", err)
			unavailable(w, "temporarily unavailable")
			return
		}
		if !ok {
			rateLimited(w, retry)
			return
		}
		next(w, r)
	}
}

// authed requires a valid access token whose session is still alive, then rate-limits per user.
func (s *Server) authed(next func(http.ResponseWriter, *http.Request, principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			unauthorized(w, "missing bearer token")
			return
		}
		c, err := s.Tokens.Verify(tok)
		if err != nil {
			unauthorized(w, "invalid or expired token")
			return
		}
		alive, err := s.Sessions.Valid(r.Context(), c.Sid)
		if err != nil {
			s.Log.Error("session check", "err", err)
			unavailable(w, "temporarily unavailable")
			return
		}
		if !alive {
			unauthorized(w, "session ended")
			return
		}
		if allowed, retry, err := s.Limiter.Allow(r.Context(), "user:"+c.Sub, 240, time.Minute); err == nil && !allowed {
			rateLimited(w, retry) // fails open on limiter errors: the token is already proven valid
			return
		}
		next(w, r, principal{UserID: c.Sub, SessionID: c.Sid})
	}
}

func (s *Server) actor(p principal, role string) event.Actor {
	return event.Actor{ID: p.UserID, Role: role}
}
