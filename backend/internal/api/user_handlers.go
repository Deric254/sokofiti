package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

func (s *Server) getUser(w http.ResponseWriter, r *http.Request, p principal) {
	user, err := s.Store.UserByID(r.Context(), p.UserID)
	if errors.Is(err, materialize.ErrNotFound) {
		unauthorized(w, "account no longer exists")
		return
	}
	consents, cerr := s.Store.Consents(r.Context(), p.UserID)
	if err != nil || cerr != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "consents": consents})
}

// PATCH /v1/users/me
func (s *Server) patchUser(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		DisplayName   *string   `json:"display_name"`
		ConsumerNeeds *[]string `json:"consumer_needs"`
		RadiusM       *int      `json:"radius_m"`
	}
	if !decode(w, r, &in) {
		return
	}
	payload := map[string]any{}
	if in.RadiusM != nil {
		if !materialize.BuyerRadii[*in.RadiusM] {
			badRequest(w, "radius_m must be 500, 1000, 2000, 5000 or 10000")
			return
		}
		payload["radius_m"] = *in.RadiusM
	}
	if in.DisplayName != nil {
		name, ok := cleanText(*in.DisplayName, 80)
		if !ok {
			badRequest(w, "display_name must be 1-80 characters")
			return
		}
		payload["display_name"] = name
	}
	if in.ConsumerNeeds != nil {
		needs, ok := cleanNeeds(*in.ConsumerNeeds)
		if !ok {
			badRequest(w, "consumer_needs: at most 20 distinct entries of 1-50 characters")
			return
		}
		payload["consumer_needs"] = needs
	}
	if len(payload) == 0 {
		badRequest(w, "nothing to update")
		return
	}
	id, err := s.Emitter.Emit(r.Context(), "user.updated", s.actor(p, "buyer"), event.Subject{ID: p.UserID, Type: "user"}, payload)
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	if !s.Store.WaitApplied(r.Context(), id, applyTimeout) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	user, err := s.Store.UserByID(r.Context(), p.UserID)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user})
}

func cleanNeeds(in []string) ([]string, bool) {
	if len(in) > 20 {
		return nil, false
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, n := range in {
		c, ok := cleanText(n, 50)
		if !ok {
			return nil, false
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out, true
}

// DELETE /v1/users/me — anonymises the account, suspends any shop, ends every session.
func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request, p principal) {
	subject := event.Subject{ID: p.UserID, Type: "user"}
	if sel, err := s.Store.SellerByUser(r.Context(), p.UserID); err == nil {
		if _, err := s.Emitter.Emit(r.Context(), "seller.suspended", s.actor(p, "seller"),
			event.Subject{ID: sel.ID, Type: "seller"}, map[string]string{"reason": "owner deleted account"}); err != nil {
			s.Log.Error("emit", "err", err)
			unavailable(w, "could not delete right now; try again shortly")
			return
		}
	}
	id, err := s.Emitter.Emit(r.Context(), "user.deleted", s.actor(p, "buyer"), subject, map[string]string{})
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not delete right now; try again shortly")
		return
	}
	if err := s.Sessions.RevokeAll(r.Context(), p.UserID); err != nil {
		s.Log.Error("revoke all", "err", err)
	}
	s.Store.WaitApplied(r.Context(), id, applyTimeout) // best effort: tokens are already dead
	w.WriteHeader(http.StatusNoContent)
}

// POST /v1/users/me/consent
func (s *Server) setConsent(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		Purpose string `json:"purpose"`
		Granted *bool  `json:"granted"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !materialize.ConsentPurposes[in.Purpose] || in.Purpose == "terms" || in.Granted == nil {
		badRequest(w, "purpose must be marketing, analytics or discount_unlock, and granted must be true or false")
		return
	}
	if in.Purpose == "discount_unlock" && *in.Granted {
		// Granting without the form would make a member who left no email or age bracket.
		badRequest(w, "discount_unlock is granted by unlocking a discount (POST /v1/discount/unlock); here it can only be withdrawn")
		return
	}
	typ := "consent.revoked"
	if *in.Granted {
		typ = "consent.granted"
	}
	id, err := s.Emitter.Emit(r.Context(), typ, s.actor(p, "buyer"), event.Subject{ID: p.UserID, Type: "user"},
		map[string]string{"purpose": in.Purpose})
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	if !s.Store.WaitApplied(r.Context(), id, 2*time.Second) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	consents, err := s.Store.Consents(r.Context(), p.UserID)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"consents": consents})
}
