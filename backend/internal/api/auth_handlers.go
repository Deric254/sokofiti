package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/auth"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/phone"
)

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
}

func (s *Server) tokensFor(userID, sid, refresh string) (tokenResponse, error) {
	access, err := s.Tokens.Issue(userID, sid)
	return tokenResponse{access, refresh, "Bearer", int(s.Tokens.TTL().Seconds())}, err
}

// POST /v1/auth/otp — always answers 202 for any well-formed number, known or not.
func (s *Server) requestOTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone string `json:"phone"`
	}
	if !decode(w, r, &in) {
		return
	}
	p, err := phone.Normalize(in.Phone)
	if err != nil {
		badRequest(w, "enter a valid phone number")
		return
	}
	retry, err := s.OTP.Request(r.Context(), p, s.clientIP(r))
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		rateLimited(w, retry)
	case err != nil:
		s.Log.Error("otp request", "err", err)
		unavailable(w, "could not send a code right now; try again shortly")
	default:
		writeJSON(w, http.StatusAccepted, map[string]int{
			"expires_in": int(auth.OTPTTL.Seconds()), "resend_after": int(auth.ResendCooldown.Seconds())})
	}
}

// POST /v1/auth/signup
func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone            string `json:"phone"`
		Code             string `json:"code"`
		DisplayName      string `json:"display_name"`
		AcceptTerms      bool   `json:"accept_terms"`
		MarketingConsent bool   `json:"marketing_consent"`
	}
	if !decode(w, r, &in) {
		return
	}
	p, err := phone.Normalize(in.Phone)
	name, nameOK := cleanText(in.DisplayName, 80)
	switch {
	case err != nil:
		badRequest(w, "enter a valid phone number")
		return
	case !nameOK:
		badRequest(w, "display_name must be 1-80 characters")
		return
	case !in.AcceptTerms:
		badRequest(w, "you must accept the terms to create an account")
		return
	}
	if !s.verifyOTP(w, r, p, in.Code) {
		return
	}
	// One signup attempt per number per 10s: serialises the check-then-create below.
	if ok, retry, err := s.Limiter.Allow(r.Context(), "signup-lock:"+p, 1, 10*time.Second); err != nil {
		unavailable(w, "temporarily unavailable")
		return
	} else if !ok {
		rateLimited(w, retry)
		return
	}
	if _, err := s.Store.UserByPhone(r.Context(), p); err == nil {
		conflict(w, "an account with this number already exists; log in instead")
		return
	} else if !errors.Is(err, materialize.ErrNotFound) {
		s.Log.Error("lookup user", "err", err)
		internalErr(w)
		return
	}

	uid := event.NewUUID()
	actor, subject := event.Actor{ID: uid, Role: "buyer"}, event.Subject{ID: uid, Type: "user"}
	steps := []struct {
		typ     string
		payload any
	}{
		{"user.created", map[string]any{"phone": p, "display_name": name}},
		{"consent.granted", map[string]any{"purpose": "terms", "version": termsVersion}},
	}
	if in.MarketingConsent {
		steps = append(steps, struct {
			typ     string
			payload any
		}{"consent.granted", map[string]any{"purpose": "marketing"}})
	}
	var last string
	for _, st := range steps {
		if last, err = s.Emitter.Emit(r.Context(), st.typ, actor, subject, st.payload); err != nil {
			if errors.Is(err, emit.ErrRejected) { // lost a race for this number: the reducer refused the second account
				conflict(w, "an account with this number already exists; log in instead")
				return
			}
			s.Log.Error("emit", "type", st.typ, "err", err)
			unavailable(w, "could not create your account right now; try again shortly")
			return
		}
	}
	// Events for one subject are applied in order, so seeing the last one means the account exists.
	// Without confirmation we issue no tokens: the signup may have lost a race and been parked.
	if !s.Store.Applied(r.Context(), last) {
		unavailable(w, "your account is still being created; try logging in in a moment")
		return
	}
	user, err := s.Store.UserByID(r.Context(), uid)
	if errors.Is(err, materialize.ErrNotFound) { // lost a race for this number: the loser's create was parked
		conflict(w, "an account with this number already exists; log in instead")
		return
	}
	if err != nil {
		s.Log.Error("read user", "err", err)
		internalErr(w)
		return
	}
	sid, refresh, err := s.Sessions.Create(r.Context(), uid)
	if err != nil {
		s.Log.Error("create session", "err", err)
		internalErr(w)
		return
	}
	tokens, err := s.tokensFor(uid, sid, refresh)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user": user, "tokens": tokens})
}

// POST /v1/auth/login
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone string `json:"phone"`
		Code  string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	p, err := phone.Normalize(in.Phone)
	if err != nil {
		badRequest(w, "enter a valid phone number")
		return
	}
	if !s.verifyOTP(w, r, p, in.Code) {
		return
	}
	user, err := s.Store.UserByPhone(r.Context(), p)
	if errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "no account for this number; sign up first") // only reachable after proving the number
		return
	}
	if err != nil {
		s.Log.Error("lookup user", "err", err)
		internalErr(w)
		return
	}
	sid, refresh, err := s.Sessions.Create(r.Context(), user.ID)
	if err != nil {
		s.Log.Error("create session", "err", err)
		internalErr(w)
		return
	}
	tokens, err := s.tokensFor(user.ID, sid, refresh)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "tokens": tokens})
}

// verifyOTP writes the error response itself and reports whether the code was valid.
func (s *Server) verifyOTP(w http.ResponseWriter, r *http.Request, p, code string) bool {
	err := s.OTP.Verify(r.Context(), p, code)
	switch {
	case err == nil:
		return true
	case errors.Is(err, auth.ErrBadCode):
		writeErr(w, http.StatusUnauthorized, "invalid_code", "that code is wrong or has expired")
	default:
		s.Log.Error("otp verify", "err", err)
		unavailable(w, "temporarily unavailable")
	}
	return false
}

// POST /v1/auth/refresh — rotates the refresh token; replaying an old one ends the session.
func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RefreshToken string `json:"refresh_token"`
	}
	if !decode(w, r, &in) {
		return
	}
	uid, sid, next, err := s.Sessions.Rotate(r.Context(), in.RefreshToken)
	if errors.Is(err, auth.ErrInvalidRefresh) {
		unauthorized(w, "invalid refresh token; log in again")
		return
	}
	if err != nil {
		s.Log.Error("rotate", "err", err)
		unavailable(w, "temporarily unavailable")
		return
	}
	tokens, err := s.tokensFor(uid, sid, next)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

// POST /v1/auth/logout
func (s *Server) logout(w http.ResponseWriter, r *http.Request, p principal) {
	if err := s.Sessions.Revoke(r.Context(), p.UserID, p.SessionID); err != nil {
		s.Log.Error("revoke", "err", err)
		unavailable(w, "temporarily unavailable")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /v1/auth/me
func (s *Server) me(w http.ResponseWriter, r *http.Request, p principal) {
	user, err := s.Store.UserByID(r.Context(), p.UserID)
	if errors.Is(err, materialize.ErrNotFound) {
		unauthorized(w, "account no longer exists")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	out := map[string]any{"user": user, "seller": nil}
	if sel, err := s.Store.SellerByUser(r.Context(), p.UserID); err == nil {
		out["seller"] = sel
	}
	writeJSON(w, http.StatusOK, out)
}
