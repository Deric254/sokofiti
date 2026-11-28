package store

import (
	"context"

	"github.com/lib/pq"
)

// Discount is a buyer's view of one listing's member discount. The member price and the amount saved
// are filled in only when the buyer has unlocked this listing and their discount_unlock consent is
// still granted; otherwise they are zero and omitted, so a locked listing cannot leak its base price.
type Discount struct {
	Percent          float64 `json:"percent"`
	Unlocked         bool    `json:"unlocked"`
	MemberPriceCents int64   `json:"member_price_cents,omitempty"`
	SavedCents       int64   `json:"saved_cents,omitempty"`
}

// Discounts returns the discount view of each listing for the buyer, keyed by listing id. The consent
// check is part of the read: the moment consent is revoked, every listing reads as locked again,
// whatever any cache or earlier response said.
func (s *Store) Discounts(ctx context.Context, buyerID string, listingIDs []string) (map[string]Discount, error) {
	out := make(map[string]Discount, len(listingIDs))
	if len(listingIDs) == 0 {
		return out, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT l.id, l.markup_percent::FLOAT8, du.listing_id IS NOT NULL,
			CASE WHEN du.listing_id IS NOT NULL THEN l.base_price_cents ELSE 0 END,
			CASE WHEN du.listing_id IS NOT NULL THEN l.display_price_cents - l.base_price_cents ELSE 0 END
		FROM listings l
		LEFT JOIN discount_unlocks du ON du.listing_id = l.id AND du.user_id = $1
			AND EXISTS (SELECT 1 FROM consents c WHERE c.user_id = $1 AND c.purpose = 'discount_unlock' AND c.granted)
		WHERE l.id = ANY($2::UUID[])`, buyerID, pq.Array(listingIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var d Discount
		if err := rows.Scan(&id, &d.Percent, &d.Unlocked, &d.MemberPriceCents, &d.SavedCents); err != nil {
			return nil, err
		}
		out[id] = d
	}
	return out, rows.Err()
}
