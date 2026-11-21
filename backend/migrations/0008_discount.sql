-- Week 8: the member-discount gate (spec 3.3) and consent evidence (spec Part C5).
--
-- email, age_bracket and gender are captured only by the discount gate, in the same transaction that
-- records the buyer's consent (see materialize.discountUnlocked), and are erased when that consent
-- is revoked or the account is deleted.
ALTER TABLE users ADD COLUMN IF NOT EXISTS email TEXT;
ALTER TABLE users ADD COLUMN IF NOT EXISTS age_bracket TEXT CHECK (age_bracket IN ('18-24', '25-34', '35-44', '45-54', '55+'));
ALTER TABLE users ADD COLUMN IF NOT EXISTS gender TEXT CHECK (gender IN ('male', 'female', 'prefer_not_to_say'));

-- The platform's ed25519 signature over the event that recorded the consent: proof of who granted
-- what, to which policy version, when. Rows written before Week 8 carry ''.
ALTER TABLE consent_log ADD COLUMN IF NOT EXISTS signature TEXT NOT NULL DEFAULT '';

-- One row per (buyer, listing) the buyer has unlocked. Holds no price: the member price is read from
-- the listing, and only while the buyer's discount_unlock consent is granted.
CREATE TABLE IF NOT EXISTS discount_unlocks (
    user_id    UUID NOT NULL,
    listing_id UUID NOT NULL,
    event_id   UUID NOT NULL,
    at         TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (user_id, listing_id)
);
