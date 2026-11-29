package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

var validRadius = map[int]bool{500: true, 1000: true, 2000: true, 5000: true}

// POST /v1/sellers/register — any user can open one shop.
func (s *Server) registerSeller(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		ShopName string  `json:"shop_name"`
		Lat      float64 `json:"lat"`
		Lng      float64 `json:"lng"`
		RadiusM  int     `json:"radius_m"`
	}
	if !decode(w, r, &in) {
		return
	}
	name, ok := cleanText(in.ShopName, 120)
	if in.RadiusM == 0 {
		in.RadiusM = 2000
	}
	switch {
	case !ok:
		badRequest(w, "shop_name must be 1-120 characters")
		return
	case in.Lat < -90 || in.Lat > 90 || in.Lng < -180 || in.Lng > 180 || (in.Lat == 0 && in.Lng == 0):
		badRequest(w, "a valid shop location is required")
		return
	case !validRadius[in.RadiusM]:
		badRequest(w, "radius_m must be 500, 1000, 2000 or 5000")
		return
	}
	if _, err := s.Store.SellerByUser(r.Context(), p.UserID); err == nil {
		conflict(w, "you already have a shop")
		return
	} else if !errors.Is(err, materialize.ErrNotFound) {
		internalErr(w)
		return
	}
	if ok, retry, err := s.Limiter.Allow(r.Context(), "seller-lock:"+p.UserID, 1, 10*time.Second); err != nil {
		unavailable(w, "temporarily unavailable")
		return
	} else if !ok {
		rateLimited(w, retry)
		return
	}
	sellerID := event.NewUUID()
	id, err := s.Emitter.Emit(r.Context(), "seller.created", s.actor(p, "seller"), event.Subject{ID: sellerID, Type: "seller"},
		map[string]any{"user_id": p.UserID, "shop_name": name, "lat": in.Lat, "lng": in.Lng, "radius_m": in.RadiusM})
	if errors.Is(err, emit.ErrRejected) { // two requests raced: the database let exactly one shop claim this user
		conflict(w, "you already have a shop")
		return
	}
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not register right now; try again shortly")
		return
	}
	if !s.Store.Applied(r.Context(), id) {
		unavailable(w, "your shop is still being created; check again in a moment")
		return
	}
	sel, err := s.Store.SellerByUser(r.Context(), p.UserID)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"seller": sel})
}

// GET /v1/sellers/me
func (s *Server) getSeller(w http.ResponseWriter, r *http.Request, p principal) {
	sel, err := s.Store.SellerByUser(r.Context(), p.UserID)
	if errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "you have not registered a shop")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seller": sel})
}

// PATCH /v1/sellers/me — name, radius, till number and KRA PIN; moving a shop needs re-verification (later).
// An empty till_number or kra_pin clears it.
func (s *Server) patchSeller(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		ShopName   *string `json:"shop_name"`
		RadiusM    *int    `json:"radius_m"`
		TillNumber *string `json:"till_number"`
		KRAPin     *string `json:"kra_pin"`
	}
	if !decode(w, r, &in) {
		return
	}
	payload := map[string]any{}
	if in.ShopName != nil {
		name, ok := cleanText(*in.ShopName, 120)
		if !ok {
			badRequest(w, "shop_name must be 1-120 characters")
			return
		}
		payload["shop_name"] = name
	}
	if in.RadiusM != nil {
		if !validRadius[*in.RadiusM] {
			badRequest(w, "radius_m must be 500, 1000, 2000 or 5000")
			return
		}
		payload["radius_m"] = *in.RadiusM
	}
	if in.TillNumber != nil {
		till := strings.TrimSpace(*in.TillNumber)
		if till != "" && !materialize.ValidTill(till) {
			badRequest(w, "till_number must be 5-7 digits")
			return
		}
		payload["till_number"] = till
	}
	if in.KRAPin != nil {
		pin := strings.ToUpper(strings.TrimSpace(*in.KRAPin))
		if pin != "" && !materialize.ValidKRAPin(pin) {
			badRequest(w, "kra_pin must look like A123456789Z")
			return
		}
		payload["kra_pin"] = pin
	}
	if len(payload) == 0 {
		badRequest(w, "nothing to update")
		return
	}
	sel, err := s.Store.SellerByUser(r.Context(), p.UserID)
	if errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "you have not registered a shop")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	if sel.Status == "suspended" {
		writeErr(w, http.StatusForbidden, "forbidden", "this shop is suspended")
		return
	}
	if till, _ := payload["till_number"].(string); till != "" {
		if other, err := s.Store.SellerByTill(r.Context(), till); err == nil && other.ID != sel.ID {
			conflict(w, "that till number is registered to another shop")
			return
		}
	}
	id, err := s.Emitter.Emit(r.Context(), "seller.updated", s.actor(p, "seller"), event.Subject{ID: sel.ID, Type: "seller"}, payload)
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	if !s.Store.Applied(r.Context(), id) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	sel, err = s.Store.SellerByUser(r.Context(), p.UserID)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seller": sel})
}
