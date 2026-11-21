package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

const discountPerMinute = 30

// attachDiscounts fills in each card's member-discount view for the buyer. It is read fresh for every
// response and is never part of a cached body: a revoked consent must take effect on the next request.
func (s *Server) attachDiscounts(ctx context.Context, buyerID string, cards []card) error {
	ids := make([]string, len(cards))
	for i, c := range cards {
		ids[i] = c.ID
	}
	ds, err := s.Store.Discounts(ctx, buyerID, ids)
	if err != nil {
		return err
	}
	for i := range cards {
		if d, ok := ds[cards[i].ID]; ok {
			cards[i].Discount = &d
		}
	}
	return nil
}

// attachViewDiscounts does the same for listing views (the detail page and the saved list).
func (s *Server) attachViewDiscounts(ctx context.Context, buyerID string, views []map[string]any) error {
	ids := make([]string, len(views))
	for i, v := range views {
		ids[i] = v["id"].(string)
	}
	ds, err := s.Store.Discounts(ctx, buyerID, ids)
	if err != nil {
		return err
	}
	for _, v := range views {
		if d, ok := ds[v["id"].(string)]; ok {
			v["discount"] = d
		}
	}
	return nil
}

// discountResponse is what unlocking returns: the buyer's view of the discount on that listing.
func discountResponse(listingID string, displayCents int64, d store.Discount) map[string]any {
	return map[string]any{"discount": map[string]any{
		"listing_id": listingID, "unlocked": d.Unlocked, "percent": d.Percent, "price_cents": displayCents,
		"member_price_cents": d.MemberPriceCents, "saved_cents": d.SavedCents,
	}}
}

// POST /v1/discount/unlock — spec 3.3. The first unlock needs the form and the buyer's consent; once
// the buyer is a member, {listing_id} alone unlocks any other listing.
func (s *Server) unlockDiscount(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		ListingID     string    `json:"listing_id"`
		Email         *string   `json:"email"`
		AgeBracket    *string   `json:"age_bracket"`
		Gender        *string   `json:"gender"`
		ConsumerNeeds *[]string `json:"consumer_needs"`
		Consent       *bool     `json:"consent"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !uuidRe.MatchString(in.ListingID) {
		badRequest(w, "listing_id is required")
		return
	}
	l, ok := s.liveListingByID(w, r, in.ListingID)
	if !ok {
		return
	}
	if l.SellerUserID == p.UserID {
		badRequest(w, "you cannot unlock a discount on your own listing")
		return
	}
	if allowed, retry, err := s.Limiter.Allow(r.Context(), "discount:"+p.UserID, discountPerMinute, time.Minute); err != nil {
		unavailable(w, "temporarily unavailable")
		return
	} else if !allowed {
		rateLimited(w, retry)
		return
	}

	// Already unlocked: no form, no new event.
	got, err := s.Store.Discounts(r.Context(), p.UserID, []string{l.ID})
	if err != nil {
		internalErr(w)
		return
	}
	if d := got[l.ID]; d.Unlocked {
		writeJSON(w, http.StatusOK, discountResponse(l.ID, l.DisplayCents, d))
		return
	}
	consents, err := s.Store.Consents(r.Context(), p.UserID)
	if err != nil {
		internalErr(w)
		return
	}
	member := consents["discount_unlock"]

	payload := map[string]any{"listing_id": l.ID, "base_price_cents": l.BasePriceCents,
		"display_price_cents": l.DisplayCents, "saved_cents": l.DisplayCents - l.BasePriceCents}
	hasForm := in.Email != nil || in.AgeBracket != nil || in.Gender != nil || in.ConsumerNeeds != nil
	switch {
	case in.Consent != nil && !*in.Consent && !member:
		badRequest(w, "consent is required to unlock the member price")
		return
	case in.Consent != nil && !*in.Consent && member:
		badRequest(w, "to withdraw consent use POST /v1/users/me/consent")
		return
	case !member && (in.Consent == nil || !*in.Consent):
		badRequest(w, "consent is required to unlock the member price")
		return
	}
	if !member || hasForm {
		profile, msg := parseDiscountForm(in.Email, in.AgeBracket, in.Gender, in.ConsumerNeeds)
		if msg != "" {
			badRequest(w, msg)
			return
		}
		payload["profile"] = profile
	}
	if !member {
		payload["consent"] = map[string]any{"version": privacyVersion}
	}
	id, err := s.Emitter.Emit(r.Context(), "discount.unlocked", s.actor(p, "buyer"), event.Subject{ID: p.UserID, Type: "user"}, payload)
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not unlock right now; try again shortly")
		return
	}
	if !s.Store.WaitApplied(r.Context(), id, applyTimeout) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	got, err = s.Store.Discounts(r.Context(), p.UserID, []string{l.ID})
	if err != nil {
		internalErr(w)
		return
	}
	d := got[l.ID]
	if !d.Unlocked { // the database refused it: consent was withdrawn meanwhile, or the listing vanished
		conflict(w, "could not unlock this listing; try again")
		return
	}
	writeJSON(w, http.StatusOK, discountResponse(l.ID, l.DisplayCents, d))
}

// parseDiscountForm validates the unlock form. The returned message is empty when the form is valid.
func parseDiscountForm(email, age, gender *string, needs *[]string) (map[string]any, string) {
	if email == nil || age == nil {
		return nil, "email and age_bracket are required"
	}
	e := strings.ToLower(strings.TrimSpace(*email))
	if !materialize.ValidEmail(e) {
		return nil, "email is not a valid address"
	}
	if !materialize.AgeBrackets[*age] {
		return nil, "age_bracket must be 18-24, 25-34, 35-44, 45-54 or 55+"
	}
	profile := map[string]any{"email": e, "age_bracket": *age}
	if gender != nil {
		if !materialize.Genders[*gender] {
			return nil, "gender must be male, female or prefer_not_to_say"
		}
		profile["gender"] = *gender
	}
	if needs != nil {
		canon := make(map[string]string, len(materialize.NeedCategories))
		for _, n := range materialize.NeedCategories {
			canon[strings.ToLower(n)] = n
		}
		seen := map[string]bool{}
		out := make([]string, 0, len(*needs))
		for _, n := range *needs {
			c, ok := canon[strings.ToLower(strings.TrimSpace(n))]
			if !ok {
				return nil, "consumer_needs must be chosen from " + strings.Join(materialize.NeedCategories, ", ")
			}
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
		profile["consumer_needs"] = out
	}
	return profile, ""
}
