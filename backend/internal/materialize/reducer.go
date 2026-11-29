// Package materialize folds the event log into queryable state.
package materialize

import (
	"encoding/json"
	"fmt"
	"math"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

// Stmt is one parameterised SQL statement.
type Stmt struct {
	SQL  string
	Args []any
}

const (
	MaxPriceCents = 1_000_000_000_00 // KES 1 billion, as cents
	minMarkup     = 5.0
	maxMarkup     = 20.0
	defaultMarkup = 10.0
)

// BuyerRadii are the browsing radii a buyer may choose, in metres (spec 1.5).
var BuyerRadii = map[int]bool{500: true, 1000: true, 2000: true, 5000: true, 10000: true}

var (
	phoneRe     = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	conditions  = map[string]bool{"new": true, "used_like_new": true, "used_good": true, "used_fair": true}
	radii       = map[int]bool{500: true, 1000: true, 2000: true, 5000: true}
	transitions = map[string][]string{ // listing status -> allowed sources
		"published": {"draft", "flagged"},
		"flagged":   {"draft", "published"},
		"expired":   {"published"},
		"sold":      {"published"},
		"deleted":   {"draft", "published", "flagged", "expired"}, // a sold listing is a sale record and stays
	}
)

// Reduce is pure: it maps an event to the SQL that applies it. Event types that carry no
// derived state in this phase return no statements. Malformed payloads return an error.
func Reduce(e event.Event) ([]Stmt, error) {
	stmts, err := reduce(e)
	if err != nil {
		return nil, &PayloadError{err}
	}
	return stmts, nil
}

// PayloadError marks an event whose payload can never be applied; retrying cannot help.
type PayloadError struct{ Err error }

func (p *PayloadError) Error() string { return p.Err.Error() }
func (p *PayloadError) Unwrap() error { return p.Err }

func reduce(e event.Event) ([]Stmt, error) {
	switch e.Type {
	case "user.created":
		return userCreated(e)
	case "user.updated":
		return userUpdated(e)
	case "user.deleted":
		return []Stmt{
			{`UPDATE users SET phone_e164 = NULL, display_name = NULL, consumer_needs = '[]', email = NULL, age_bracket = NULL, gender = NULL,
				is_premium = false, premium_expires_at = NULL, deleted_at = $2, updated_at = $2 WHERE id = $1`,
				[]any{e.Subject.ID, e.Timestamp}},
			{`DELETE FROM consents WHERE user_id = $1`, []any{e.Subject.ID}},
			{`DELETE FROM discount_unlocks WHERE user_id = $1`, []any{e.Subject.ID}},
			// a deleted account leaves no behavioural trail: searches and swipes go, the deck audit is anonymised
			{`DELETE FROM search_log WHERE user_id = $1`, []any{e.Subject.ID}},
			{`DELETE FROM swipes WHERE buyer_id = $1`, []any{e.Subject.ID}},
			{`UPDATE deck_audit SET buyer_id = '00000000-0000-0000-0000-000000000000' WHERE buyer_id = $1`, []any{e.Subject.ID}},
		}, nil
	case "discount.unlocked":
		return discountUnlocked(e)
	case "gap.alert_triggered":
		return gapAlertTriggered(e)
	case "gap.alert_resolved":
		return gapAlertResolved(e)
	case "sale.recorded":
		return saleRecorded(e)
	case "sale.assigned":
		return saleAssigned(e)
	case "listing.stock_set":
		return listingStockSet(e)
	case "invoice.attempted", "invoice.signed", "invoice.deferred", "invoice.failed", "invoice.uncertain", "invoice.requeued":
		return invoiceEvent(e)
	case "payment.initiated":
		return paymentInitiated(e)
	case "payment.completed":
		return paymentCompleted(e)
	case "payment.failed":
		return paymentFailed(e)
	case "payment.unmatched":
		return paymentUnmatched(e)
	case "wallet.lock":
		return walletLock(e)
	case "wallet.capture":
		return walletSettle(e, "capture")
	case "wallet.release":
		return walletSettle(e, "release")
	case "consent.granted":
		return consent(e, true)
	case "consent.revoked":
		return consent(e, false)
	case "seller.updated":
		return sellerUpdated(e)
	case "search.executed":
		return searchExecuted(e)
	case "swipe.right", "swipe.left", "swipe.up", "swipe.down":
		return swiped(e)
	case "deck.assembled":
		return deckAssembled(e)
	case "capture.accepted":
		return captureAccepted(e)
	case "capture.verified":
		return captureVerified(e)
	case "seller.created":
		return sellerCreated(e)
	case "seller.verified":
		return sellerStatus(e, "verified"), nil
	case "seller.suspended":
		return sellerStatus(e, "suspended"), nil
	case "listing.created":
		return listingCreated(e)
	case "listing.updated":
		return listingUpdated(e)
	case "listing.published":
		return listingPublished(e)
	case "listing.renewed":
		return listingRenewed(e)
	case "listing.deleted":
		return listingStatus(e, "deleted"), nil
	case "listing.flagged":
		return listingFlagged(e)
	case "listing.expired":
		return listingStatus(e, "expired"), nil
	case "listing.sold":
		return listingStatus(e, "sold"), nil
	}
	return nil, nil
}

func decode(e event.Event, v any) error {
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return fmt.Errorf("%s payload: %w", e.Type, err)
	}
	return nil
}

func userCreated(e event.Event) ([]Stmt, error) {
	var p struct {
		Phone       string  `json:"phone"`
		DisplayName *string `json:"display_name"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !phoneRe.MatchString(p.Phone) {
		return nil, fmt.Errorf("user.created: phone must be E.164")
	}
	return []Stmt{{`INSERT INTO users (id, phone_e164, display_name, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $4) ON CONFLICT (id) DO NOTHING`,
		[]any{e.Subject.ID, p.Phone, trimPtr(p.DisplayName), e.Timestamp}}}, nil
}

func userUpdated(e event.Event) ([]Stmt, error) {
	var p struct {
		DisplayName      *string          `json:"display_name"`
		ConsumerNeeds    *json.RawMessage `json:"consumer_needs"`
		IsPremium        *bool            `json:"is_premium"`
		PremiumExpiresAt *time.Time       `json:"premium_expires_at"`
		RadiusM          *int             `json:"radius_m"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if p.RadiusM != nil && !BuyerRadii[*p.RadiusM] {
		return nil, fmt.Errorf("user.updated: radius_m must be 500, 1000, 2000, 5000 or 10000")
	}
	var needs any
	if p.ConsumerNeeds != nil {
		if len(*p.ConsumerNeeds) == 0 || (*p.ConsumerNeeds)[0] != '[' {
			return nil, fmt.Errorf("user.updated: consumer_needs must be an array")
		}
		needs = string(*p.ConsumerNeeds)
	}
	return []Stmt{{`UPDATE users SET
			display_name = COALESCE($2, display_name),
			consumer_needs = COALESCE($3::JSONB, consumer_needs),
			is_premium = COALESCE($4, is_premium),
			premium_expires_at = COALESCE($5, premium_expires_at),
			radius_m = COALESCE($7, radius_m),
			updated_at = $6
		WHERE id = $1 AND deleted_at IS NULL`,
		[]any{e.Subject.ID, trimPtr(p.DisplayName), needs, p.IsPremium, p.PremiumExpiresAt, e.Timestamp, p.RadiusM}}}, nil
}

func sellerCreated(e event.Event) ([]Stmt, error) {
	var p struct {
		UserID   string  `json:"user_id"`
		ShopName string  `json:"shop_name"`
		Lat      float64 `json:"lat"`
		Lng      float64 `json:"lng"`
		RadiusM  int     `json:"radius_m"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if p.RadiusM == 0 {
		p.RadiusM = 2000
	}
	switch {
	case !validUUID(p.UserID):
		return nil, fmt.Errorf("seller.created: user_id must be a uuid")
	case strings.TrimSpace(p.ShopName) == "" || len(p.ShopName) > 120:
		return nil, fmt.Errorf("seller.created: shop_name must be 1..120 chars")
	case !validCoords(p.Lat, p.Lng):
		return nil, fmt.Errorf("seller.created: invalid coordinates")
	case !radii[p.RadiusM]:
		return nil, fmt.Errorf("seller.created: radius_m must be 500, 1000, 2000 or 5000")
	}
	return []Stmt{{`INSERT INTO sellers (id, user_id, shop_name, lat, lng, radius_m, location, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, ST_SetSRID(ST_MakePoint($5, $4), 4326)::GEOGRAPHY, $7, $7) ON CONFLICT (id) DO NOTHING`,
		[]any{e.Subject.ID, p.UserID, strings.TrimSpace(p.ShopName), p.Lat, p.Lng, p.RadiusM, e.Timestamp},
	},
		// A top-up lives on the payment's partition and can be consumed before this shop exists: the ledger already
		// holds the credit. Catch the balances up to the ledger, so creation order can never lose money.
		{recomputeBalances, []any{e.Subject.ID, e.Timestamp}}}, nil
}

var (
	tillRe   = regexp.MustCompile(`^[0-9]{5,7}$`)
	kraPinRe = regexp.MustCompile(`^[AP][0-9]{9}[A-Z]$`)
)

// ValidTill reports whether s is a Lipa na M-Pesa till or paybill number (5-7 digits).
func ValidTill(s string) bool { return tillRe.MatchString(s) }

// ValidKRAPin reports whether s has the shape of a KRA PIN: A (individual) or P (company), nine digits, a letter.
func ValidKRAPin(s string) bool { return kraPinRe.MatchString(s) }

func sellerUpdated(e event.Event) ([]Stmt, error) {
	var p struct {
		ShopName   *string `json:"shop_name"`
		RadiusM    *int    `json:"radius_m"`
		TillNumber *string `json:"till_number"`
		KRAPin     *string `json:"kra_pin"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if p.ShopName != nil && (strings.TrimSpace(*p.ShopName) == "" || len(*p.ShopName) > 120) {
		return nil, fmt.Errorf("seller.updated: shop_name must be 1..120 chars")
	}
	if p.RadiusM != nil && !radii[*p.RadiusM] {
		return nil, fmt.Errorf("seller.updated: radius_m must be 500, 1000, 2000 or 5000")
	}
	// an empty string clears the value
	if p.TillNumber != nil && *p.TillNumber != "" && !ValidTill(*p.TillNumber) {
		return nil, fmt.Errorf("seller.updated: till_number must be 5-7 digits")
	}
	if p.KRAPin != nil && *p.KRAPin != "" && !ValidKRAPin(*p.KRAPin) {
		return nil, fmt.Errorf("seller.updated: kra_pin must look like A123456789Z")
	}
	return []Stmt{{`UPDATE sellers SET shop_name = COALESCE($2, shop_name), radius_m = COALESCE($3, radius_m),
		till_number = CASE WHEN $5::TEXT IS NULL THEN till_number ELSE NULLIF($5::TEXT, '') END,
		kra_pin = CASE WHEN $6::TEXT IS NULL THEN kra_pin ELSE NULLIF($6::TEXT, '') END,
		updated_at = $4 WHERE id = $1`, []any{e.Subject.ID, trimPtr(p.ShopName), p.RadiusM, e.Timestamp, p.TillNumber, p.KRAPin}}}, nil
}

// ConsentPurposes are the purposes a user can grant or revoke. "terms" can be granted only.
var ConsentPurposes = map[string]bool{"marketing": true, "analytics": true, "discount_unlock": true, "terms": true}

func consent(e event.Event, granted bool) ([]Stmt, error) {
	var p struct {
		Purpose string `json:"purpose"`
		Version string `json:"version"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !ConsentPurposes[p.Purpose] {
		return nil, fmt.Errorf("%s: unknown purpose %q", e.Type, p.Purpose)
	}
	if p.Purpose == "terms" && !granted {
		return nil, fmt.Errorf("%s: terms acceptance cannot be revoked", e.Type)
	}
	stmts := consentStmts(e, p.Purpose, p.Version, granted)
	if p.Purpose == "discount_unlock" && !granted {
		// Withdrawing consent withdraws what it paid for: the data the gate captured and every unlock.
		// Guarded on the consent row so a revoke that arrives after a newer grant cannot erase the new data.
		stmts = append(stmts,
			Stmt{`UPDATE users SET email = NULL, age_bracket = NULL, gender = NULL, consumer_needs = '[]', updated_at = $2
				WHERE id = $1 AND ` + consentNotGranted, []any{e.Subject.ID, e.Timestamp}},
			Stmt{`DELETE FROM discount_unlocks WHERE user_id = $1 AND ` + consentNotGranted, []any{e.Subject.ID}})
	}
	return stmts, nil
}

// consentStmts records one consent decision: an audit row (with the event's signature as evidence) and
// the current state per purpose. A decision older than the current state never overwrites it.
func consentStmts(e event.Event, purpose, version string, granted bool) []Stmt {
	return []Stmt{
		{`INSERT INTO consent_log (event_id, user_id, purpose, version, granted, at, signature) VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (event_id) DO NOTHING`, []any{e.ID, e.Subject.ID, purpose, version, granted, e.Timestamp, e.Signature}},
		{`INSERT INTO consents (user_id, purpose, granted, updated_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (user_id, purpose) DO UPDATE SET granted = EXCLUDED.granted, updated_at = EXCLUDED.updated_at
			WHERE consents.updated_at <= EXCLUDED.updated_at`, []any{e.Subject.ID, purpose, granted, e.Timestamp}},
	}
}

// Conditions on the discount_unlock consent of the user bound as $1. Every statement that stores or
// reveals what the discount gate collects carries one, so the database refuses it without consent
// whatever order events arrive or are replayed in.
const (
	consentGranted    = `EXISTS (SELECT 1 FROM consents c WHERE c.user_id = $1 AND c.purpose = 'discount_unlock' AND c.granted)`
	consentNotGranted = `EXISTS (SELECT 1 FROM consents c WHERE c.user_id = $1 AND c.purpose = 'discount_unlock' AND NOT c.granted)`
)

// What the discount gate accepts (spec 3.3).
var (
	AgeBrackets = map[string]bool{"18-24": true, "25-34": true, "35-44": true, "45-54": true, "55+": true}
	Genders     = map[string]bool{"male": true, "female": true, "prefer_not_to_say": true}
	// NeedCategories are the "high-frequency needs" a buyer can pick, in display order.
	NeedCategories = []string{"Electronics", "Fashion", "Home", "Food", "Agriculture", "Services", "Vehicles", "Other"}
)

// ValidEmail accepts a single plain address (no display name, no comments), at most 254 characters,
// with a dotted domain.
func ValidEmail(s string) bool {
	if len(s) > 254 || strings.ContainsAny(s, " \t\r\n<>(),;:\"") {
		return false
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s {
		return false
	}
	at := strings.LastIndex(s, "@")
	local, domain := s[:at], s[at+1:]
	return len(local) <= 64 && strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".") && !strings.Contains(domain, "..")
}

// discountUnlocked applies a buyer unlocking a listing's member price. When the event carries the
// consent block (the first unlock) the consent is recorded in the same transaction, before the
// statements that depend on it.
func discountUnlocked(e event.Event) ([]Stmt, error) {
	var p struct {
		ListingID         string `json:"listing_id"`
		BasePriceCents    int64  `json:"base_price_cents"`
		DisplayPriceCents int64  `json:"display_price_cents"`
		SavedCents        int64  `json:"saved_cents"`
		Profile           *struct {
			Email         string    `json:"email"`
			AgeBracket    string    `json:"age_bracket"`
			Gender        *string   `json:"gender"`
			ConsumerNeeds *[]string `json:"consumer_needs"`
		} `json:"profile"`
		Consent *struct {
			Version string `json:"version"`
		} `json:"consent"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !validUUID(e.Subject.ID) || e.Subject.Type != "user":
		return nil, fmt.Errorf("discount.unlocked: subject must be the user")
	case !validUUID(p.ListingID):
		return nil, fmt.Errorf("discount.unlocked: listing_id must be a uuid")
	case p.BasePriceCents <= 0 || p.DisplayPriceCents < p.BasePriceCents || p.SavedCents != p.DisplayPriceCents-p.BasePriceCents:
		return nil, fmt.Errorf("discount.unlocked: inconsistent prices")
	}
	var stmts []Stmt
	if p.Consent != nil {
		stmts = append(stmts, consentStmts(e, "discount_unlock", p.Consent.Version, true)...)
	}
	if pr := p.Profile; pr != nil {
		switch {
		case !ValidEmail(pr.Email):
			return nil, fmt.Errorf("discount.unlocked: invalid email")
		case !AgeBrackets[pr.AgeBracket]:
			return nil, fmt.Errorf("discount.unlocked: invalid age_bracket")
		case pr.Gender != nil && !Genders[*pr.Gender]:
			return nil, fmt.Errorf("discount.unlocked: invalid gender")
		}
		needs := ""
		if pr.ConsumerNeeds != nil {
			seen := map[string]bool{}
			for _, n := range *pr.ConsumerNeeds {
				if !slices.Contains(NeedCategories, n) || seen[n] {
					return nil, fmt.Errorf("discount.unlocked: consumer_needs must be distinct entries of %v", NeedCategories)
				}
				seen[n] = true
			}
			b, _ := json.Marshal(*pr.ConsumerNeeds)
			needs = string(b)
		}
		stmts = append(stmts, Stmt{`UPDATE users SET email = $2, age_bracket = $3, gender = $4,
				consumer_needs = COALESCE(NULLIF($5, '')::JSONB, consumer_needs), updated_at = $6
			WHERE id = $1 AND deleted_at IS NULL AND ` + consentGranted,
			[]any{e.Subject.ID, pr.Email, pr.AgeBracket, pr.Gender, needs, e.Timestamp}})
	}
	return append(stmts, Stmt{`INSERT INTO discount_unlocks (user_id, listing_id, event_id, at)
			SELECT $1, l.id, $3, $4 FROM listings l
			WHERE l.id = $2 AND EXISTS (SELECT 1 FROM users u WHERE u.id = $1 AND u.deleted_at IS NULL) AND ` + consentGranted + `
			ON CONFLICT (user_id, listing_id) DO NOTHING`, []any{e.Subject.ID, p.ListingID, e.ID, e.Timestamp}}), nil
}

var (
	imageKeyRe   = regexp.MustCompile(`^captures/[0-9a-f-]{36}/[0-9a-f-]{36}\.jpg$`)
	sensorHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func captureAccepted(e event.Event) ([]Stmt, error) {
	var p struct {
		SellerID    string          `json:"seller_id"`
		ImageKey    string          `json:"image_key"`
		ContentType string          `json:"content_type"`
		Bytes       int             `json:"bytes"`
		Width       int             `json:"width"`
		Height      int             `json:"height"`
		SensorHash  string          `json:"sensor_hash"`
		Nonce       string          `json:"nonce"`
		ExifAt      time.Time       `json:"exif_at"`
		Lat         float64         `json:"lat"`
		Lng         float64         `json:"lng"`
		AccuracyM   float64         `json:"accuracy_m"`
		Proof       json.RawMessage `json:"proof"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !validUUID(p.SellerID) || !validUUID(p.Nonce):
		return nil, fmt.Errorf("capture.accepted: seller_id and nonce must be uuids")
	case !imageKeyRe.MatchString(p.ImageKey) || p.ContentType != "image/jpeg":
		return nil, fmt.Errorf("capture.accepted: invalid image reference")
	case !sensorHashRe.MatchString(p.SensorHash):
		return nil, fmt.Errorf("capture.accepted: sensor_hash must be hex sha-256")
	case p.Bytes <= 0 || p.Width <= 0 || p.Height <= 0 || p.ExifAt.IsZero():
		return nil, fmt.Errorf("capture.accepted: invalid image metadata")
	case !validCoords(p.Lat, p.Lng) || p.AccuracyM <= 0:
		return nil, fmt.Errorf("capture.accepted: invalid position")
	}
	proof := "{}"
	if len(p.Proof) > 0 {
		if p.Proof[0] != '{' {
			return nil, fmt.Errorf("capture.accepted: proof must be an object")
		}
		proof = string(p.Proof)
	}
	return []Stmt{{`INSERT INTO captures (id, seller_id, user_id, image_key, content_type, bytes, width, height,
			sensor_hash, nonce, exif_at, lat, lng, accuracy_m, proof, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15::JSONB, $16)
		ON CONFLICT (id) DO NOTHING`,
		[]any{e.Subject.ID, p.SellerID, e.Actor.ID, p.ImageKey, p.ContentType, p.Bytes, p.Width, p.Height,
			p.SensorHash, p.Nonce, p.ExifAt, p.Lat, p.Lng, p.AccuracyM, proof, e.Timestamp}}}, nil
}

// VerificationStatuses are the outcomes of the vision pipeline.
var VerificationStatuses = map[string]bool{"verified": true, "review": true, "rejected": true,
	"pending_enrichment": true, "enrichment_failed": true}

// captureVerified records the pipeline's verdict. Only captures still awaiting a verdict can change,
// so a redelivered or duplicate result can never overwrite a final one.
func captureVerified(e event.Event) ([]Stmt, error) {
	var p struct {
		Status       string          `json:"status"`
		Reasons      []string        `json:"reasons"`
		Verification json.RawMessage `json:"verification"`
		Enrichment   json.RawMessage `json:"enrichment"`
		Attempts     int             `json:"attempts"`
		NextRetryAt  *time.Time      `json:"next_retry_at"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !VerificationStatuses[p.Status]:
		return nil, fmt.Errorf("capture.verified: unknown status %q", p.Status)
	case p.Attempts < 0 || p.Attempts > 100:
		return nil, fmt.Errorf("capture.verified: invalid attempts")
	case len(p.Verification) == 0 || p.Verification[0] != '{':
		return nil, fmt.Errorf("capture.verified: verification must be an object")
	case p.Status == "pending_enrichment" && p.NextRetryAt == nil:
		return nil, fmt.Errorf("capture.verified: pending_enrichment needs next_retry_at")
	}
	enrichment, reasons := any(nil), "[]"
	if len(p.Enrichment) > 0 && string(p.Enrichment) != "null" {
		if p.Enrichment[0] != '{' {
			return nil, fmt.Errorf("capture.verified: enrichment must be an object")
		}
		enrichment = string(p.Enrichment)
	}
	if len(p.Reasons) > 0 {
		b, _ := json.Marshal(p.Reasons)
		reasons = string(b)
	}
	return []Stmt{{`UPDATE captures SET status = $2, verification = $3::JSONB, enrichment = $4::JSONB, reasons = $5::JSONB,
			attempts = $6, next_retry_at = $7, verified_at = $8
		WHERE id = $1 AND status IN ('accepted', 'pending_enrichment')`,
		[]any{e.Subject.ID, p.Status, string(p.Verification), enrichment, reasons, p.Attempts, p.NextRetryAt, e.Timestamp}}}, nil
}

func sellerStatus(e event.Event, status string) []Stmt {
	return []Stmt{{`UPDATE sellers SET status = $2, updated_at = $3 WHERE id = $1`,
		[]any{e.Subject.ID, status, e.Timestamp}}}
}

type listingFields struct {
	SellerID       string          `json:"seller_id"`
	Title          string          `json:"title"`
	Description    string          `json:"description"`
	Category       string          `json:"category"`
	Subcategory    string          `json:"subcategory"`
	Condition      string          `json:"condition"`
	BasePriceCents int64           `json:"base_price_cents"`
	MarkupPercent  *float64        `json:"markup_percent"`
	Lat            float64         `json:"lat"`
	Lng            float64         `json:"lng"`
	ProofChain     json.RawMessage `json:"proof_chain"`
	CaptureID      string          `json:"capture_id"`
}

func listingCreated(e event.Event) ([]Stmt, error) {
	var p listingFields
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	markup := markupOrDefault(p.MarkupPercent)
	switch {
	case !validUUID(p.SellerID):
		return nil, fmt.Errorf("listing.created: seller_id must be a uuid")
	case strings.TrimSpace(p.Title) == "" || len(p.Title) > 200:
		return nil, fmt.Errorf("listing.created: title must be 1..200 chars")
	case p.Category == "":
		return nil, fmt.Errorf("listing.created: category is required")
	case !conditions[p.Condition]:
		return nil, fmt.Errorf("listing.created: invalid condition")
	case p.BasePriceCents <= 0 || p.BasePriceCents > MaxPriceCents:
		return nil, fmt.Errorf("listing.created: base_price_cents out of range")
	case markup < minMarkup || markup > maxMarkup:
		return nil, fmt.Errorf("listing.created: markup_percent must be %v..%v", minMarkup, maxMarkup)
	case !validCoords(p.Lat, p.Lng):
		return nil, fmt.Errorf("listing.created: invalid coordinates")
	}
	proof := "{}"
	if len(p.ProofChain) > 0 {
		if p.ProofChain[0] != '{' {
			return nil, fmt.Errorf("listing.created: proof_chain must be an object")
		}
		proof = string(p.ProofChain)
	}
	var capture any
	if p.CaptureID != "" {
		if !validUUID(p.CaptureID) {
			return nil, fmt.Errorf("listing.created: capture_id must be a uuid")
		}
		capture = p.CaptureID
	}
	stmts := []Stmt{{`INSERT INTO listings (id, seller_id, title, description, category, subcategory, condition,
			base_price_cents, markup_percent, display_price_cents, lat, lng, location, proof_chain, capture_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, ST_SetSRID(ST_MakePoint($12, $11), 4326)::GEOGRAPHY, $13::JSONB, $14, $15, $15)
		ON CONFLICT (id) DO NOTHING`,
		[]any{e.Subject.ID, p.SellerID, strings.TrimSpace(p.Title), p.Description, p.Category, p.Subcategory,
			p.Condition, p.BasePriceCents, markup, DisplayPrice(p.BasePriceCents, markup), p.Lat, p.Lng, proof, capture, e.Timestamp}}}
	if capture != nil { // the photo is now spent: it can back no other listing
		stmts = append(stmts, Stmt{`UPDATE captures SET status = 'attached' WHERE id = $1 AND status IN ('verified', 'review')`, []any{capture}})
	}
	return stmts, nil
}

// listingUpdated applies seller-editable fields. Display price is recomputed in SQL from the
// resulting base price and markup, so the buffer can never drift from either.
func listingUpdated(e event.Event) ([]Stmt, error) {
	var p struct {
		Title          *string  `json:"title"`
		Description    *string  `json:"description"`
		BasePriceCents *int64   `json:"base_price_cents"`
		Category       *string  `json:"category"`
		Subcategory    *string  `json:"subcategory"`
		Condition      *string  `json:"condition"`
		MarkupPercent  *float64 `json:"markup_percent"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case p.Title != nil && (strings.TrimSpace(*p.Title) == "" || len(*p.Title) > 200):
		return nil, fmt.Errorf("listing.updated: title must be 1..200 chars")
	case p.BasePriceCents != nil && (*p.BasePriceCents <= 0 || *p.BasePriceCents > MaxPriceCents):
		return nil, fmt.Errorf("listing.updated: base_price_cents out of range")
	case p.Condition != nil && !conditions[*p.Condition]:
		return nil, fmt.Errorf("listing.updated: invalid condition")
	case p.Category != nil && strings.TrimSpace(*p.Category) == "":
		return nil, fmt.Errorf("listing.updated: category must not be empty")
	case p.MarkupPercent != nil && (*p.MarkupPercent < minMarkup || *p.MarkupPercent > maxMarkup):
		return nil, fmt.Errorf("listing.updated: markup_percent must be %v..%v", minMarkup, maxMarkup)
	}
	return []Stmt{{`UPDATE listings SET
			title = COALESCE($2, title),
			description = COALESCE($3, description),
			category = COALESCE($6, category),
			subcategory = COALESCE($7, subcategory),
			condition = COALESCE($8, condition),
			markup_percent = COALESCE($9::NUMERIC, markup_percent),
			base_price_cents = COALESCE($4::BIGINT, base_price_cents),
			display_price_cents = COALESCE($4::BIGINT, base_price_cents)
				+ (COALESCE($4::BIGINT, base_price_cents) * (COALESCE($9::NUMERIC, markup_percent) * 100)::BIGINT + 5000) / 10000,
			updated_at = $5
		WHERE id = $1 AND status IN ('draft', 'published', 'flagged')`,
		[]any{e.Subject.ID, trimPtr(p.Title), p.Description, p.BasePriceCents, e.Timestamp, p.Category, p.Subcategory, p.Condition, p.MarkupPercent}}}, nil
}

var imageKeyPublicRe = regexp.MustCompile(`^public/listings/[0-9a-f-]{36}\.jpg$`)

// listingPublished makes a draft live. expires_at and the stripped public image are optional so that
// events from older producers still apply.
func listingPublished(e event.Event) ([]Stmt, error) {
	var p struct {
		ExpiresAt      *time.Time `json:"expires_at"`
		PublicImageKey *string    `json:"public_image_key"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if p.PublicImageKey != nil && !imageKeyPublicRe.MatchString(*p.PublicImageKey) {
		return nil, fmt.Errorf("listing.published: invalid public_image_key")
	}
	return []Stmt{{`UPDATE listings SET status = 'published', published_at = COALESCE(published_at, $2), expires_at = $3,
			public_image_key = COALESCE($4, public_image_key), flag_reason = NULL, updated_at = $2
		WHERE id = $1 AND status IN ('draft', 'flagged')`,
		[]any{e.Subject.ID, e.Timestamp, p.ExpiresAt, p.PublicImageKey}}}, nil
}

// listingRenewed extends a live listing, or relists an expired one, for another term.
func listingRenewed(e event.Event) ([]Stmt, error) {
	var p struct {
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if p.ExpiresAt == nil {
		return nil, fmt.Errorf("listing.renewed: expires_at is required")
	}
	return []Stmt{{`UPDATE listings SET status = 'published', expires_at = $2, updated_at = $3
		WHERE id = $1 AND status IN ('published', 'expired')`, []any{e.Subject.ID, *p.ExpiresAt, e.Timestamp}}}, nil
}

// FlagReasons are the recorded reasons a listing was held for review.
var FlagReasons = map[string]bool{"capture_review": true, "category_mismatch": true, "no_object_detected": true, "object_inconclusive": true}

func listingFlagged(e event.Event) ([]Stmt, error) {
	var p struct {
		Reason string `json:"reason"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if p.Reason != "" && !FlagReasons[p.Reason] {
		return nil, fmt.Errorf("listing.flagged: unknown reason %q", p.Reason)
	}
	return []Stmt{{`UPDATE listings SET status = 'flagged', flag_reason = NULLIF($2, ''), updated_at = $3
		WHERE id = $1 AND status IN ('draft', 'published')`, []any{e.Subject.ID, p.Reason, e.Timestamp}}}, nil
}

// listingStatus applies the simple terminal transitions (expired, sold, deleted); illegal ones match no row.
func listingStatus(e event.Event, to string) []Stmt {
	from := transitions[to]
	holders := make([]string, len(from))
	args := []any{e.Subject.ID, to, e.Timestamp}
	for i, f := range from {
		holders[i] = fmt.Sprintf("$%d", i+4)
		args = append(args, f)
	}
	return []Stmt{{fmt.Sprintf(`UPDATE listings SET status = $2, updated_at = $3,
			sold_at = CASE WHEN $2 = 'sold' THEN $3 ELSE sold_at END
		WHERE id = $1 AND status IN (%s)`, strings.Join(holders, ", ")), args}}
}

// DisplayPrice is base + markup%, rounded half-up, in integer cents (no float drift on money).
func DisplayPrice(baseCents int64, markupPercent float64) int64 {
	bp := int64(math.Round(markupPercent * 100))
	return baseCents + (baseCents*bp+5000)/10000
}

func markupOrDefault(m *float64) float64 {
	if m == nil {
		return defaultMarkup
	}
	return *m
}

func trimPtr(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}

func validCoords(lat, lng float64) bool {
	return lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180 && !(lat == 0 && lng == 0)
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validUUID(s string) bool { return uuidRe.MatchString(s) }

// swiped records a buyer's action on a listing. The counter statement runs before the upsert so a
// repeated right swipe (a client retry, or an event replay with a new id) is never counted twice.
func swiped(e event.Event) ([]Stmt, error) {
	action := strings.TrimPrefix(e.Type, "swipe.")
	if !validUUID(e.Actor.ID) || !validUUID(e.Subject.ID) {
		return nil, fmt.Errorf("%s: actor and subject must be uuids", e.Type)
	}
	// Lock the listing row FIRST. The right-swipe counter below asks "has this buyer already swiped right?";
	// under READ COMMITTED that question is answered from the statement's snapshot, so two concurrent taps by
	// one buyer would both see "no" and both count. With the row lock held first, the second tap's statement
	// starts after the first committed and sees its swipe row.
	stmts := []Stmt{{`SELECT 1 FROM listings WHERE id = $1 FOR UPDATE`, []any{e.Subject.ID}}}
	if action == "right" {
		stmts = append(stmts, Stmt{`UPDATE listings SET right_swipes = right_swipes + 1
			WHERE id = $1 AND NOT EXISTS (SELECT 1 FROM swipes WHERE buyer_id = $2 AND listing_id = $1 AND action = 'right')`,
			[]any{e.Subject.ID, e.Actor.ID}})
	}
	return append(stmts,
		Stmt{`UPDATE listings SET last_swiped_at = GREATEST(COALESCE(last_swiped_at, $2), $2) WHERE id = $1`, []any{e.Subject.ID, e.Timestamp}},
		Stmt{`INSERT INTO swipes (buyer_id, listing_id, action, at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (buyer_id, listing_id) DO UPDATE SET action = EXCLUDED.action, at = EXCLUDED.at WHERE swipes.at <= EXCLUDED.at`,
			[]any{e.Actor.ID, e.Subject.ID, action, e.Timestamp}}), nil
}

const maxDeckSlots = 12

// deckAssembled records one deck: an audit row per slot, and one impression per listing shown.
func deckAssembled(e event.Event) ([]Stmt, error) {
	var p struct {
		Slots []struct {
			Listing    string  `json:"listing_id"`
			Seller     string  `json:"seller_id"`
			Type       string  `json:"slot_type"`
			Score      float64 `json:"score"`
			Boost      float64 `json:"boost_applied"`
			NewListing bool    `json:"new_listing"`
		} `json:"slots"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !validUUID(e.Actor.ID) || !validUUID(e.Subject.ID) {
		return nil, fmt.Errorf("deck.assembled: actor and subject must be uuids")
	}
	if len(p.Slots) == 0 || len(p.Slots) > maxDeckSlots {
		return nil, fmt.Errorf("deck.assembled: a deck has 1..%d slots", maxDeckSlots)
	}
	seen := map[string]bool{}
	var stmts []Stmt
	for i, sl := range p.Slots {
		switch {
		case !validUUID(sl.Listing) || !validUUID(sl.Seller):
			return nil, fmt.Errorf("deck.assembled: slot %d needs listing and seller uuids", i)
		case sl.Type != "organic" && sl.Type != "global":
			return nil, fmt.Errorf("deck.assembled: slot %d has invalid slot_type", i)
		case math.IsNaN(sl.Score) || math.IsInf(sl.Score, 0) || math.IsNaN(sl.Boost) || math.IsInf(sl.Boost, 0):
			return nil, fmt.Errorf("deck.assembled: slot %d has a non-finite number", i)
		case seen[sl.Listing]:
			return nil, fmt.Errorf("deck.assembled: listing shown twice in one deck")
		}
		seen[sl.Listing] = true
		stmts = append(stmts,
			Stmt{`INSERT INTO deck_audit (deck_id, position, buyer_id, listing_id, seller_id, slot_type, score, boost_applied, new_listing, assembled_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (deck_id, position) DO NOTHING`,
				[]any{e.Subject.ID, i + 1, e.Actor.ID, sl.Listing, sl.Seller, sl.Type, sl.Score, sl.Boost, sl.NewListing, e.Timestamp}},
			Stmt{`UPDATE listings SET impressions = impressions + 1 WHERE id = $1`, []any{sl.Listing}})
	}
	return stmts, nil
}

var cellRe = regexp.MustCompile(`^-?[0-9]{1,2}\.[0-9]{2},-?[0-9]{1,3}\.[0-9]{2}$`)

// SearchSources are how a search was answered.
var SearchSources = map[string]bool{"vector": true, "fts": true, "none": true}

// searchExecuted records one search. The query text is bounded and the location, if any, must already
// be a coarse (2-decimal, ~1 km) cell: the log never holds a precise position.
func searchExecuted(e event.Event) ([]Stmt, error) {
	var p struct {
		Query       string          `json:"query"`
		Parsed      json.RawMessage `json:"parsed"`
		ResultCount int             `json:"result_count"`
		Source      string          `json:"source"`
		LatencyMs   int             `json:"latency_ms"`
		Cell        string          `json:"cell"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	q := strings.TrimSpace(p.Query)
	switch {
	case !validUUID(e.Actor.ID) || !validUUID(e.Subject.ID):
		return nil, fmt.Errorf("search.executed: actor and subject must be uuids")
	case q == "" || utf8.RuneCountInString(q) > 200:
		return nil, fmt.Errorf("search.executed: query must be 1..200 characters")
	case !SearchSources[p.Source]:
		return nil, fmt.Errorf("search.executed: invalid source %q", p.Source)
	case p.ResultCount < 0 || p.LatencyMs < 0:
		return nil, fmt.Errorf("search.executed: negative count or latency")
	case p.Cell != "" && !cellRe.MatchString(p.Cell):
		return nil, fmt.Errorf("search.executed: cell must be a 2-decimal coordinate pair")
	}
	parsed := "{}"
	if len(p.Parsed) > 0 && string(p.Parsed) != "null" {
		if p.Parsed[0] != '{' {
			return nil, fmt.Errorf("search.executed: parsed must be an object")
		}
		parsed = string(p.Parsed)
	}
	return []Stmt{{`INSERT INTO search_log (id, user_id, query, parsed, result_count, source, latency_ms, cell, at)
		VALUES ($1, $2, $3, $4::JSONB, $5, $6, $7, NULLIF($8, ''), $9) ON CONFLICT (id) DO NOTHING`,
		[]any{e.Subject.ID, e.Actor.ID, q, parsed, p.ResultCount, p.Source, p.LatencyMs, p.Cell, e.Timestamp}}}, nil
}
