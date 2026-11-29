package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/enrich"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/imaging"
	"github.com/dericbi/sokofiti/backend/internal/listing"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/internal/vision"
)

const (
	publicImageSide    = 1024
	publicImageQuality = 85
)

// loadShop returns the caller's shop, writing the error response if there is none or it is suspended.
func (s *Server) loadShop(w http.ResponseWriter, r *http.Request, p principal) (store.Seller, bool) {
	sel, err := s.Store.SellerByUser(r.Context(), p.UserID)
	switch {
	case errors.Is(err, materialize.ErrNotFound):
		writeErr(w, http.StatusForbidden, "forbidden", "register a shop first")
	case err != nil:
		s.Log.Error("seller lookup", "err", err)
		internalErr(w)
	case sel.Status == "suspended":
		writeErr(w, http.StatusForbidden, "forbidden", "this shop is suspended")
	default:
		return sel, true
	}
	return store.Seller{}, false
}

// ownedListing loads a listing the caller owns. Anything else, including deleted listings and other
// sellers' listings, is a plain 404 so existence is not revealed.
func (s *Server) ownedListing(w http.ResponseWriter, r *http.Request, p principal) (store.Listing, bool) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		badRequest(w, "invalid listing id")
		return store.Listing{}, false
	}
	l, err := s.Store.ListingByID(r.Context(), id)
	if errors.Is(err, materialize.ErrNotFound) || (err == nil && (l.SellerUserID != p.UserID || l.Status == "deleted")) {
		notFound(w, "listing not found")
		return store.Listing{}, false
	}
	if err != nil {
		s.Log.Error("read listing", "err", err)
		internalErr(w)
		return store.Listing{}, false
	}
	return l, true
}

func invalidState(w http.ResponseWriter, msg string) {
	writeErr(w, http.StatusConflict, "invalid_state", msg)
}

// sellerView is what a shop owner sees: the base price they set, never the buyer-facing price or markup.
func sellerView(l store.Listing, captureReasons []string) map[string]any {
	v := map[string]any{
		"id": l.ID, "status": l.Status, "title": l.Title, "description": l.Description,
		"category": l.Category, "subcategory": l.Subcategory, "condition": l.Condition,
		"base_price_cents": l.BasePriceCents, "location": map[string]float64{"lat": l.Lat, "lng": l.Lng},
		"capture_id": l.CaptureID, "created_at": l.CreatedAt, "published_at": l.PublishedAt,
		"expires_at": l.ExpiresAt, "sold_at": l.SoldAt, "quantity": l.Quantity,
	}
	if l.ShortCode != "" {
		v["short_code"] = l.ShortCode
	}
	if l.PublicImageKey != "" {
		v["image_url"] = "/v1/listings/" + l.ID + "/image"
	}
	if l.Status == "flagged" {
		v["message"] = flaggedMessage(l.FlagReason, captureReasons)
	}
	return v
}

// buyerView is the public face of a live listing: the display price only; the base price stays hidden.
func buyerView(l store.Listing) map[string]any {
	return map[string]any{
		"id": l.ID, "title": l.Title, "description": l.Description, "category": l.Category,
		"subcategory": l.Subcategory, "condition": l.Condition, "price_cents": l.DisplayCents,
		"location": map[string]float64{"lat": l.Lat, "lng": l.Lng}, "shop": map[string]string{"name": l.ShopName},
		"published_at": l.PublishedAt, "image_url": "/v1/listings/" + l.ID + "/image",
	}
}

func flaggedMessage(reason string, captureReasons []string) string {
	switch reason {
	case "category_mismatch", "object_inconclusive":
		return reasonMessages["category_mismatch"]
	case "no_object_detected":
		return reasonMessages["no_object_detected"]
	case "capture_review":
		return captureMessage("review", captureReasons)
	}
	return "A reviewer will check this listing before it goes live."
}

// fieldInput is the optional seller-editable text of a listing, as sent.
type fieldInput struct {
	Title, Description, Category, Subcategory, Condition *string
}

// fieldValues are the cleaned values; Set records which fields the seller actually supplied.
type fieldValues struct {
	Title, Description, Category, Subcategory, Condition string
	Set                                                  map[string]bool
}

// parse validates and cleans the supplied fields. The second result is a user-facing error message.
func (in fieldInput) parse() (fieldValues, string) {
	v := fieldValues{Set: map[string]bool{}}
	if in.Title != nil {
		t, ok := cleanText(*in.Title, 120)
		if !ok {
			return v, "title must be 1-120 characters"
		}
		v.Title, v.Set["title"] = t, true
	}
	if in.Description != nil {
		d, ok := cleanText(*in.Description, 600)
		if !ok {
			return v, "description must be 1-600 characters"
		}
		v.Description, v.Set["description"] = d, true
	}
	if (in.Category == nil) != (in.Subcategory == nil) {
		return v, "category and subcategory must be given together"
	}
	if in.Category != nil {
		c, sb, ok := enrich.Canonical(*in.Category, *in.Subcategory)
		if !ok {
			return v, "unknown category or subcategory"
		}
		v.Category, v.Subcategory, v.Set["category"] = c, sb, true
	}
	if in.Condition != nil {
		if !slices.Contains(enrich.Conditions, *in.Condition) {
			return v, "condition must be new, used_like_new, used_good or used_fair"
		}
		v.Condition, v.Set["condition"] = *in.Condition, true
	}
	return v, ""
}

// consistency applies the Week 4 object-consistency rule to the detections stored on a capture.
// It returns "" when the category is consistent or no detector ran.
func consistency(verification json.RawMessage, category string) string {
	var v struct {
		Yolo struct {
			Status     string             `json:"status"`
			Detections []vision.Detection `json:"detections"`
		} `json:"yolo"`
	}
	if json.Unmarshal(verification, &v) != nil || v.Yolo.Status != "ok" {
		return ""
	}
	if r := vision.CheckConsistency(v.Yolo.Detections, category).Result; r != "pass" {
		return r
	}
	return ""
}

// POST /v1/listings — turn a verified capture into a draft (or, with publish, a live listing).
func (s *Server) createListing(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		CaptureID      string  `json:"capture_id"`
		BasePriceCents *int64  `json:"base_price_cents"`
		Title          *string `json:"title"`
		Description    *string `json:"description"`
		Category       *string `json:"category"`
		Subcategory    *string `json:"subcategory"`
		Condition      *string `json:"condition"`
		Publish        bool    `json:"publish"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !uuidRe.MatchString(in.CaptureID) {
		badRequest(w, "capture_id must be a valid id")
		return
	}
	if in.BasePriceCents == nil || *in.BasePriceCents <= 0 || *in.BasePriceCents > materialize.MaxPriceCents {
		badRequest(w, "base_price_cents must be a positive whole number of cents")
		return
	}
	mine, msg := fieldInput{in.Title, in.Description, in.Category, in.Subcategory, in.Condition}.parse()
	if msg != "" {
		badRequest(w, msg)
		return
	}
	shop, ok := s.loadShop(w, r, p)
	if !ok {
		return
	}
	c, err := s.Store.CaptureForListing(r.Context(), in.CaptureID, p.UserID)
	if errors.Is(err, materialize.ErrNotFound) || (err == nil && c.SellerID != shop.ID) {
		notFound(w, "capture not found")
		return
	}
	if err != nil {
		s.Log.Error("read capture", "err", err)
		internalErr(w)
		return
	}
	switch c.Status {
	case "verified", "review":
	case "attached":
		writeErr(w, http.StatusConflict, "capture_used", "this photo already backs a listing")
		return
	case "accepted", "pending_enrichment":
		writeErr(w, http.StatusConflict, "not_ready", "we are still checking this photo; try again in a moment")
		return
	default: // rejected, enrichment_failed
		writeErr(w, http.StatusUnprocessableEntity, "capture_unusable", captureMessage(c.Status, c.Reasons))
		return
	}
	if d, within := listing.WithinShop(shop.Lat, shop.Lng, c.Lat, c.Lng); !within {
		s.Log.Info("listing refused: photo too far from shop", "metres", int(d))
		writeErr(w, http.StatusUnprocessableEntity, "location_too_far",
			"the photo was taken more than 100 m from your shop; take it at your shop, or re-verify your shop location")
		return
	}

	// Seller input wins; the AI suggestion fills the rest.
	var suggested enrich.Enrichment
	if len(c.Enrichment) > 0 {
		_ = json.Unmarshal(c.Enrichment, &suggested)
	}
	pick := func(key, own, ai string) string {
		if mine.Set[key] {
			return own
		}
		return ai
	}
	title := pick("title", mine.Title, suggested.Title)
	desc := pick("description", mine.Description, suggested.Description)
	cat := pick("category", mine.Category, suggested.Category)
	sub := pick("category", mine.Subcategory, suggested.Subcategory)
	cond := pick("condition", mine.Condition, suggested.Condition)
	if title == "" || desc == "" || cat == "" || sub == "" || cond == "" {
		badRequest(w, "we could not suggest details for this photo: provide title, description, category, subcategory and condition")
		return
	}

	flagReason := ""
	if c.Status == "review" {
		flagReason = "capture_review"
	} else if r := consistency(c.Verification, cat); r != "" {
		flagReason = r
	}

	// Refuse before saving anything: a shop that may not publish must not be left with an orphan draft.
	if in.Publish && flagReason == "" {
		if status, msg := s.publishChecks(shop); status != 0 {
			writeErr(w, status, "seller_not_verified", msg+"; save it as a draft instead (publish=false)")
			return
		}
	}
	id := event.NewUUID()
	subject, actor := event.Subject{ID: id, Type: "listing"}, s.actor(p, "seller")
	proofChain := map[string]any{"capture_id": c.ID, "proof": c.Proof, "verification": c.Verification}
	last, err := s.Emitter.Emit(r.Context(), "listing.created", actor, subject, map[string]any{
		"seller_id": shop.ID, "capture_id": c.ID, "title": title, "description": desc, "category": cat,
		"subcategory": sub, "condition": cond, "base_price_cents": *in.BasePriceCents,
		"markup_percent": s.Listings.MarkupFor(cat), "lat": c.Lat, "lng": c.Lng, "proof_chain": proofChain,
	}, event.WithGeo(event.Geo{Lat: c.Lat, Lng: c.Lng}))
	if errors.Is(err, emit.ErrRejected) { // two requests raced for one photo: the database let exactly one listing claim it
		if used, uerr := s.Store.ListingExistsForCapture(r.Context(), c.ID); uerr == nil && used {
			writeErr(w, http.StatusConflict, "capture_used", "this photo already backs a listing")
			return
		}
	}
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	switch {
	case flagReason != "":
		last, err = s.Emitter.Emit(r.Context(), "listing.flagged", actor, subject, map[string]string{"reason": flagReason})
	case in.Publish:
		last, err = s.publish(r.Context(), actor, subject, id, c.ImageKey)
	}
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "your listing was saved as a draft but could not be completed; open it and try again")
		return
	}
	if !s.Store.Applied(r.Context(), last) {
		// Two requests raced for one photo: the database lets exactly one listing claim it and the
		// other event is parked, so it never applies. Tell the loser plainly.
		if used, err := s.Store.ListingExistsForCapture(r.Context(), c.ID); err == nil && used {
			writeErr(w, http.StatusConflict, "capture_used", "this photo already backs a listing")
			return
		}
		unavailable(w, "your listing is still being created; check your listings in a moment")
		return
	}
	l, err := s.Store.ListingByID(r.Context(), id)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"listing": sellerView(l, c.Reasons)})
}

// publishChecks enforces that only activated shops go live (configurable until payments exist).
func (s *Server) publishChecks(shop store.Seller) (int, string) {
	if s.Listings.RequireVerifiedSeller && shop.Status != "verified" {
		return http.StatusForbidden, "activate your shop to publish listings"
	}
	return 0, ""
}

// publish builds the stripped public image and emits listing.published.
func (s *Server) publish(ctx context.Context, actor event.Actor, subject event.Subject, listingID, captureImageKey string) (string, error) {
	original, err := s.Blobs.Get(ctx, captureImageKey)
	if err != nil {
		return "", fmt.Errorf("read capture image: %w", err)
	}
	clean, err := imaging.ReencodeJPEG(original, publicImageSide, publicImageQuality) // drops EXIF incl. GPS
	if err != nil {
		return "", fmt.Errorf("prepare public image: %w", err)
	}
	key := "public/listings/" + listingID + ".jpg"
	if err := s.Blobs.Put(ctx, key, "image/jpeg", clean); err != nil {
		return "", fmt.Errorf("store public image: %w", err)
	}
	return s.Emitter.Emit(ctx, "listing.published", actor, subject, map[string]any{
		"expires_at": s.Listings.ExpiresAt(s.Now()).UTC().Format(time.RFC3339), "public_image_key": key})
}

// finish waits for an event to apply and returns the refreshed seller view.
func (s *Server) finish(w http.ResponseWriter, r *http.Request, id, eventID string, status int) {
	if !s.Store.Applied(r.Context(), eventID) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	l, err := s.Store.ListingByID(r.Context(), id)
	if err != nil {
		internalErr(w)
		return
	}
	writeJSON(w, status, map[string]any{"listing": sellerView(l, nil)})
}

// POST /v1/listings/{id}/publish
func (s *Server) publishListing(w http.ResponseWriter, r *http.Request, p principal) {
	l, ok := s.ownedListing(w, r, p)
	if !ok {
		return
	}
	shop, ok := s.loadShop(w, r, p)
	if !ok {
		return
	}
	switch l.Status {
	case "draft":
	case "flagged":
		invalidState(w, "this listing is under review and cannot be published yet")
		return
	default:
		invalidState(w, "only a draft can be published")
		return
	}
	if status, msg := s.publishChecks(shop); status != 0 {
		writeErr(w, status, "seller_not_verified", msg)
		return
	}
	c, err := s.Store.CaptureForListing(r.Context(), l.CaptureID, p.UserID)
	if err != nil {
		internalErr(w)
		return
	}
	id, err := s.publish(r.Context(), s.actor(p, "seller"), event.Subject{ID: l.ID, Type: "listing"}, l.ID, c.ImageKey)
	if err != nil {
		s.Log.Error("publish", "err", err)
		unavailable(w, "could not publish right now; try again shortly")
		return
	}
	s.finish(w, r, l.ID, id, http.StatusOK)
}

// PATCH /v1/listings/{id}
func (s *Server) patchListing(w http.ResponseWriter, r *http.Request, p principal) {
	var in struct {
		Title          *string `json:"title"`
		Description    *string `json:"description"`
		Category       *string `json:"category"`
		Subcategory    *string `json:"subcategory"`
		Condition      *string `json:"condition"`
		BasePriceCents *int64  `json:"base_price_cents"`
	}
	if !decode(w, r, &in) {
		return
	}
	l, ok := s.ownedListing(w, r, p)
	if !ok {
		return
	}
	v, msg := fieldInput{in.Title, in.Description, in.Category, in.Subcategory, in.Condition}.parse()
	if msg != "" {
		badRequest(w, msg)
		return
	}
	if in.BasePriceCents != nil && (*in.BasePriceCents <= 0 || *in.BasePriceCents > materialize.MaxPriceCents) {
		badRequest(w, "base_price_cents must be a positive whole number of cents")
		return
	}
	payload := map[string]any{}
	if v.Set["title"] {
		payload["title"] = v.Title
	}
	if v.Set["description"] {
		payload["description"] = v.Description
	}
	if v.Set["condition"] {
		payload["condition"] = v.Condition
	}
	if v.Set["category"] {
		payload["category"], payload["subcategory"], payload["markup_percent"] = v.Category, v.Subcategory, s.Listings.MarkupFor(v.Category)
	}
	if in.BasePriceCents != nil {
		payload["base_price_cents"] = *in.BasePriceCents
	}
	if len(payload) == 0 {
		badRequest(w, "nothing to update")
		return
	}
	switch l.Status {
	case "draft", "published", "flagged":
	default:
		invalidState(w, "this listing can no longer be edited")
		return
	}
	actor, subject := s.actor(p, "seller"), event.Subject{ID: l.ID, Type: "listing"}
	last, err := s.Emitter.Emit(r.Context(), "listing.updated", actor, subject, payload)
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	// A category the detector contradicts holds the listing for review (spec: mismatch halts publication).
	if v.Set["category"] && l.Status != "flagged" && l.CaptureID != "" {
		if c, err := s.Store.CaptureForListing(r.Context(), l.CaptureID, p.UserID); err == nil {
			if reason := consistency(c.Verification, v.Category); reason != "" {
				last, err = s.Emitter.Emit(r.Context(), "listing.flagged", actor, subject, map[string]string{"reason": reason})
				if err != nil {
					s.Log.Error("emit", "err", err)
					unavailable(w, "could not save right now; try again shortly")
					return
				}
			}
		}
	}
	s.finish(w, r, l.ID, last, http.StatusOK)
}

// DELETE /v1/listings/{id}
func (s *Server) deleteListing(w http.ResponseWriter, r *http.Request, p principal) {
	l, ok := s.ownedListing(w, r, p)
	if !ok {
		return
	}
	if l.Status == "sold" {
		invalidState(w, "a sold listing is kept as a record and cannot be deleted")
		return
	}
	id, err := s.Emitter.Emit(r.Context(), "listing.deleted", s.actor(p, "seller"), event.Subject{ID: l.ID, Type: "listing"}, map[string]string{})
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not delete right now; try again shortly")
		return
	}
	s.Store.Applied(r.Context(), id)
	w.WriteHeader(http.StatusNoContent)
}

// POST /v1/listings/{id}/sold
func (s *Server) soldListing(w http.ResponseWriter, r *http.Request, p principal) {
	l, ok := s.ownedListing(w, r, p)
	if !ok {
		return
	}
	if l.Status != "published" {
		invalidState(w, "only a live listing can be marked sold")
		return
	}
	id, err := s.Emitter.Emit(r.Context(), "listing.sold", s.actor(p, "seller"), event.Subject{ID: l.ID, Type: "listing"}, map[string]string{})
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not save right now; try again shortly")
		return
	}
	s.finish(w, r, l.ID, id, http.StatusOK)
}

// POST /v1/listings/{id}/renew — extend a live listing, or relist an expired one, for another term.
func (s *Server) renewListing(w http.ResponseWriter, r *http.Request, p principal) {
	l, ok := s.ownedListing(w, r, p)
	if !ok {
		return
	}
	if l.Status != "published" && l.Status != "expired" {
		invalidState(w, "only a live or expired listing can be renewed")
		return
	}
	shop, ok := s.loadShop(w, r, p)
	if !ok {
		return
	}
	if status, msg := s.publishChecks(shop); status != 0 {
		writeErr(w, status, "seller_not_verified", msg)
		return
	}
	id, err := s.Emitter.Emit(r.Context(), "listing.renewed", s.actor(p, "seller"), event.Subject{ID: l.ID, Type: "listing"},
		map[string]string{"expires_at": s.Listings.ExpiresAt(s.Now()).UTC().Format(time.RFC3339)})
	if err != nil {
		s.Log.Error("emit", "err", err)
		unavailable(w, "could not renew right now; try again shortly")
		return
	}
	s.finish(w, r, l.ID, id, http.StatusOK)
}

// GET /v1/listings/{id} — owners see their listing in any state; everyone else only a live one.
func (s *Server) getListing(w http.ResponseWriter, r *http.Request, p principal) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		badRequest(w, "invalid listing id")
		return
	}
	l, err := s.Store.ListingByID(r.Context(), id)
	if errors.Is(err, materialize.ErrNotFound) || (err == nil && l.Status == "deleted") {
		notFound(w, "listing not found")
		return
	}
	if err != nil {
		internalErr(w)
		return
	}
	switch {
	case l.SellerUserID == p.UserID:
		var reasons []string
		if l.Status == "flagged" && l.CaptureID != "" {
			if c, err := s.Store.CaptureForListing(r.Context(), l.CaptureID, p.UserID); err == nil {
				reasons = c.Reasons
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"listing": sellerView(l, reasons)})
	case l.Status == "published" && (l.ExpiresAt == nil || l.ExpiresAt.After(s.Now())):
		view := buyerView(l)
		if err := s.attachViewDiscounts(r.Context(), p.UserID, []map[string]any{view}); err != nil {
			internalErr(w)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"listing": view})
	default:
		notFound(w, "listing not found")
	}
}

var listingFilters = map[string]bool{"": true, "live": true, "draft": true, "sold": true, "expired": true, "flagged": true}

// GET /v1/sellers/me/listings?status=live|draft|sold|expired|flagged&limit=&cursor=
func (s *Server) myListings(w http.ResponseWriter, r *http.Request, p principal) {
	shop, ok := s.loadShop(w, r, p)
	if !ok {
		return
	}
	q := r.URL.Query()
	status := q.Get("status")
	if !listingFilters[status] {
		badRequest(w, "status must be live, draft, sold, expired or flagged")
		return
	}
	limit := 20
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 50 {
			badRequest(w, "limit must be 1-50")
			return
		}
		limit = n
	}
	items, next, err := s.Store.SellerListings(r.Context(), shop.ID, status, limit, q.Get("cursor"))
	if errors.Is(err, store.ErrBadCursor) {
		badRequest(w, "invalid cursor")
		return
	}
	if err != nil {
		s.Log.Error("list listings", "err", err)
		internalErr(w)
		return
	}
	views := make([]map[string]any, len(items))
	for i, l := range items {
		views[i] = sellerView(l, nil)
	}
	writeJSON(w, http.StatusOK, map[string]any{"listings": views, "next_cursor": next})
}

// GET /v1/listings/{id}/image — the stripped public photo of a live listing. No login required:
// it is public by design, and only exists once a listing is published.
func (s *Server) listingImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		badRequest(w, "invalid listing id")
		return
	}
	if ok, retry, err := s.Limiter.Allow(r.Context(), "img:"+s.clientIP(r), 600, time.Minute); err == nil && !ok {
		rateLimited(w, retry)
		return
	}
	l, err := s.Store.ListingByID(r.Context(), id)
	if err != nil || l.Status != "published" || l.PublicImageKey == "" {
		notFound(w, "image not found")
		return
	}
	data, err := s.Blobs.Get(r.Context(), l.PublicImageKey)
	if err != nil {
		s.Log.Error("read public image", "err", err)
		notFound(w, "image not found")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", "public, max-age=3600")
	h.Set("Content-Security-Policy", "default-src 'none'")
	_, _ = w.Write(data)
}
