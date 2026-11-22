package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

type User struct {
	ID            string   `json:"id"`
	Phone         string   `json:"phone"`
	DisplayName   string   `json:"display_name"`
	ConsumerNeeds []string `json:"consumer_needs"`
	// Email, AgeBracket and Gender exist only after the buyer unlocked a discount and consented, and
	// only for as long as that consent stands. They are returned to the user themselves, nobody else.
	Email      string    `json:"email,omitempty"`
	AgeBracket string    `json:"age_bracket,omitempty"`
	Gender     string    `json:"gender,omitempty"`
	IsPremium  bool      `json:"is_premium"`
	RadiusM    int       `json:"radius_m"`
	CreatedAt  time.Time `json:"created_at"`
}

type Seller struct {
	ID                 string  `json:"id"`
	ShopName           string  `json:"shop_name"`
	Lat                float64 `json:"lat"`
	Lng                float64 `json:"lng"`
	RadiusM            int     `json:"radius_m"`
	Status             string  `json:"status"`
	WalletBalanceCents int64   `json:"wallet_balance_cents"`
	// TillNumber and KRAPin are the shop's own payment and tax details, shown only to the shop.
	TillNumber string    `json:"till_number,omitempty"`
	KRAPin     string    `json:"kra_pin,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

const userCols = `id, COALESCE(phone_e164, ''), COALESCE(display_name, ''), consumer_needs::TEXT, COALESCE(email, ''), COALESCE(age_bracket, ''), COALESCE(gender, ''), is_premium, radius_m, created_at`

func (s *Store) scanUser(row *sql.Row) (User, error) {
	var u User
	var needs string
	err := row.Scan(&u.ID, &u.Phone, &u.DisplayName, &needs, &u.Email, &u.AgeBracket, &u.Gender, &u.IsPremium, &u.RadiusM, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, materialize.ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.ConsumerNeeds = parseStrings(needs)
	return u, nil
}

// UserByID returns a live (not deleted) user.
func (s *Store) UserByID(ctx context.Context, id string) (User, error) {
	return s.scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = $1 AND deleted_at IS NULL`, id))
}

// UserByPhone returns a live user by E.164 phone.
func (s *Store) UserByPhone(ctx context.Context, phone string) (User, error) {
	return s.scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE phone_e164 = $1 AND deleted_at IS NULL`, phone))
}

const sellerCols = `id, shop_name, lat, lng, radius_m, status, wallet_balance_cents, COALESCE(till_number, ''), COALESCE(kra_pin, ''), created_at`

func scanSeller(row *sql.Row) (Seller, error) {
	var v Seller
	err := row.Scan(&v.ID, &v.ShopName, &v.Lat, &v.Lng, &v.RadiusM, &v.Status, &v.WalletBalanceCents, &v.TillNumber, &v.KRAPin, &v.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Seller{}, materialize.ErrNotFound
	}
	return v, err
}

// SellerByUser returns the seller profile owned by a user.
func (s *Store) SellerByUser(ctx context.Context, userID string) (Seller, error) {
	return scanSeller(s.DB.QueryRowContext(ctx, `SELECT `+sellerCols+` FROM sellers WHERE user_id = $1`, userID))
}

// SellerByTill returns the shop that registered this till or paybill number.
func (s *Store) SellerByTill(ctx context.Context, till string) (Seller, error) {
	return scanSeller(s.DB.QueryRowContext(ctx, `SELECT `+sellerCols+` FROM sellers WHERE till_number = $1`, till))
}

// Consents returns the current granted/revoked state per purpose.
func (s *Store) Consents(ctx context.Context, userID string) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT purpose, granted FROM consents WHERE user_id = $1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var p string
		var g bool
		if err := rows.Scan(&p, &g); err != nil {
			return nil, err
		}
		out[p] = g
	}
	return out, rows.Err()
}

// WaitApplied blocks until the materializer has applied the event, or timeout elapses.
// It gives mutating endpoints read-your-writes without making the log synchronous.
func (s *Store) WaitApplied(ctx context.Context, eventID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		var one int
		err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM events_applied WHERE event_id = $1`, eventID).Scan(&one)
		if err == nil {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func parseStrings(jsonArr string) []string {
	var out []string
	if err := jsonUnmarshal(jsonArr, &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

type Capture struct {
	ID         string          `json:"id"`
	Status     string          `json:"status"`
	Width      int             `json:"width"`
	Height     int             `json:"height"`
	Bytes      int             `json:"bytes"`
	ExifAt     time.Time       `json:"taken_at"`
	Lat        float64         `json:"lat"`
	Lng        float64         `json:"lng"`
	CreatedAt  time.Time       `json:"created_at"`
	Reasons    []string        `json:"reasons"`
	Enrichment json.RawMessage `json:"enrichment,omitempty"`
}

// CaptureByID returns a capture owned by the given user.
func (s *Store) CaptureByID(ctx context.Context, id, userID string) (Capture, error) {
	var c Capture
	var reasons string
	var enrichment sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT id, status, width, height, bytes, exif_at, lat, lng, created_at, reasons::TEXT, enrichment::TEXT
		FROM captures WHERE id = $1 AND user_id = $2`, id, userID).
		Scan(&c.ID, &c.Status, &c.Width, &c.Height, &c.Bytes, &c.ExifAt, &c.Lat, &c.Lng, &c.CreatedAt, &reasons, &enrichment)
	if errors.Is(err, sql.ErrNoRows) {
		return Capture{}, materialize.ErrNotFound
	}
	if err != nil {
		return Capture{}, err
	}
	c.Reasons = parseStrings(reasons)
	if enrichment.Valid {
		c.Enrichment = json.RawMessage(enrichment.String)
	}
	return c, nil
}

// CaptureStatus returns a capture's status, or "" if it is not (yet) in the derived state.
func (s *Store) CaptureStatus(ctx context.Context, id string) (string, error) {
	var st string
	err := s.DB.QueryRowContext(ctx, `SELECT status FROM captures WHERE id = $1`, id).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return st, err
}

// PendingCapture is a capture whose verification is waiting for a retry.
type PendingCapture struct {
	ID, SellerID, UserID, ImageKey string
	Attempts                       int
}

// DuePending lists captures whose retry time has passed, oldest first.
func (s *Store) DuePending(ctx context.Context, now time.Time, limit int) ([]PendingCapture, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, seller_id, user_id, image_key, attempts FROM captures
		WHERE status = 'pending_enrichment' AND next_retry_at <= $1 ORDER BY next_retry_at LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingCapture
	for rows.Next() {
		var p PendingCapture
		if err := rows.Scan(&p.ID, &p.SellerID, &p.UserID, &p.ImageKey, &p.Attempts); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CaptureHashExists reports whether a photo with this SHA-256 was already accepted.
func (s *Store) CaptureHashExists(ctx context.Context, sensorHash string) (bool, error) {
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM captures WHERE sensor_hash = $1`, sensorHash).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
