package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

// Listing is one listing joined with its shop, with every column either view needs.
type Listing struct {
	ID             string
	SellerID       string
	SellerUserID   string
	ShopName       string
	Status         string
	Title          string
	Description    string
	Category       string
	Subcategory    string
	Condition      string
	BasePriceCents int64
	DisplayCents   int64
	MarkupPercent  float64
	Lat, Lng       float64
	CaptureID      string
	PublicImageKey string
	FlagReason     string
	CreatedAt      time.Time
	PublishedAt    *time.Time
	ExpiresAt      *time.Time
	SoldAt         *time.Time
	Quantity       int
	ShortCode      string
}

const listingCols = `l.id, l.seller_id, s.user_id, s.shop_name, l.status, l.title, l.description, l.category, l.subcategory,
	l.condition, l.base_price_cents, l.display_price_cents, l.markup_percent::FLOAT8, l.lat, l.lng,
	COALESCE(l.capture_id::TEXT, ''), COALESCE(l.public_image_key, ''), COALESCE(l.flag_reason, ''),
	l.created_at, l.published_at, l.expires_at, l.sold_at, l.quantity, COALESCE(l.short_code, '')`

type rowScanner interface{ Scan(dest ...any) error }

func scanListing(r rowScanner) (Listing, error) {
	var l Listing
	err := r.Scan(&l.ID, &l.SellerID, &l.SellerUserID, &l.ShopName, &l.Status, &l.Title, &l.Description, &l.Category,
		&l.Subcategory, &l.Condition, &l.BasePriceCents, &l.DisplayCents, &l.MarkupPercent, &l.Lat, &l.Lng,
		&l.CaptureID, &l.PublicImageKey, &l.FlagReason, &l.CreatedAt, &l.PublishedAt, &l.ExpiresAt, &l.SoldAt, &l.Quantity, &l.ShortCode)
	return l, err
}

// ListingByID returns a listing in any status (including deleted: callers decide what to hide).
func (s *Store) ListingByID(ctx context.Context, id string) (Listing, error) {
	l, err := scanListing(s.DB.QueryRowContext(ctx,
		`SELECT `+listingCols+` FROM listings l JOIN sellers s ON s.id = l.seller_id WHERE l.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Listing{}, materialize.ErrNotFound
	}
	return l, err
}

// ListingExistsForCapture reports whether a capture already backs a listing.
func (s *Store) ListingExistsForCapture(ctx context.Context, captureID string) (bool, error) {
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM listings WHERE capture_id = $1`, captureID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SellerListings pages through a seller's listings, newest first. status "" means all but deleted;
// "live" is an alias for published (the spec's filter name).
func (s *Store) SellerListings(ctx context.Context, sellerID, status string, limit int, cursor string) ([]Listing, string, error) {
	limit = min(max(limit, 1), 50)
	q := `SELECT ` + listingCols + ` FROM listings l JOIN sellers s ON s.id = l.seller_id WHERE l.seller_id = $1`
	args := []any{sellerID}
	if status == "live" {
		status = "published"
	}
	if status != "" {
		args = append(args, status)
		q += fmt.Sprintf(" AND l.status = $%d", len(args))
	} else {
		q += " AND l.status <> 'deleted'"
	}
	if cursor != "" {
		at, id, err := decodeCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		args = append(args, at, id)
		q += fmt.Sprintf(" AND (l.created_at, l.id) < ($%d, $%d)", len(args)-1, len(args))
	}
	args = append(args, limit+1)
	q += fmt.Sprintf(" ORDER BY l.created_at DESC, l.id DESC LIMIT $%d", len(args))
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeCursor(out[limit-1].CreatedAt, out[limit-1].ID)
	}
	return out, next, nil
}

var ErrBadCursor = errors.New("invalid cursor")

func encodeCursor(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func decodeCursor(c string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", ErrBadCursor
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	at, perr := time.Parse(time.RFC3339Nano, ts)
	if !ok || perr != nil || len(id) != 36 {
		return time.Time{}, "", ErrBadCursor
	}
	return at, id, nil
}

// CaptureForListing is everything listing creation needs to know about a capture the user owns.
type CaptureForListing struct {
	ID, SellerID, Status, ImageKey string
	Lat, Lng                       float64
	Proof, Verification            json.RawMessage
	Enrichment                     json.RawMessage // nil if none
	Reasons                        []string
}

func (s *Store) CaptureForListing(ctx context.Context, id, userID string) (CaptureForListing, error) {
	var c CaptureForListing
	var proof, verification, reasons string
	var enrichment sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT id, seller_id, status, image_key, lat, lng, proof::TEXT, verification::TEXT, enrichment::TEXT, reasons::TEXT
		FROM captures WHERE id = $1 AND user_id = $2`, id, userID).
		Scan(&c.ID, &c.SellerID, &c.Status, &c.ImageKey, &c.Lat, &c.Lng, &proof, &verification, &enrichment, &reasons)
	if errors.Is(err, sql.ErrNoRows) {
		return CaptureForListing{}, materialize.ErrNotFound
	}
	if err != nil {
		return CaptureForListing{}, err
	}
	c.Proof, c.Verification, c.Reasons = json.RawMessage(proof), json.RawMessage(verification), parseStrings(reasons)
	if enrichment.Valid {
		c.Enrichment = json.RawMessage(enrichment.String)
	}
	return c, nil
}

// DueExpiry lists published listings whose term has ended.
func (s *Store) DueExpiry(ctx context.Context, now time.Time, limit int) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM listings WHERE status = 'published' AND expires_at <= $1
		ORDER BY expires_at LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
