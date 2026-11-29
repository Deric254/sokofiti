// Package event defines the signed event envelope that is SokoFiti's source of truth.
package event

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	MaxPayloadBytes = 32 << 10
	maxFutureSkew   = 5 * time.Minute
)

// Types is the complete set of accepted event types (spec Part C1).
var Types = set(
	"user.created", "user.updated", "user.deleted",
	"seller.created", "seller.updated", "seller.verified", "seller.suspended",
	"capture.accepted", "capture.verified",
	"listing.created", "listing.published", "listing.updated", "listing.expired", "listing.sold", "listing.flagged",
	"listing.renewed", "listing.deleted",
	"swipe.right", "swipe.left", "swipe.up", "swipe.down",
	"search.executed",
	"intent.request_deal", "intent.whatsapp_click", "intent.directions_click",
	"discount.unlocked",
	"payment.initiated", "payment.completed", "payment.failed", "payment.unmatched",
	"sale.recorded", "sale.assigned", "listing.stock_set",
	"invoice.attempted", "invoice.signed", "invoice.deferred", "invoice.failed", "invoice.uncertain", "invoice.requeued",
	"wallet.topup", "wallet.lock", "wallet.capture", "wallet.release",
	"consent.granted", "consent.revoked",
	"claim.page_viewed", "claim.completed",
	"premium.subscribed", "premium.cancelled",
	"boost.purchased",
	"bulk_intent.created", "bulk_pledge.created", "bulk_bid.created", "bulk_bid.accepted",
	"deck.assembled",
	"gap.alert_triggered", "gap.alert_resolved",
)

var roles = set("buyer", "seller", "corporate", "admin", "system")

var (
	uuidRe    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	keyIDRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	subjectRe = regexp.MustCompile(`^[a-z_]{1,32}$`)
)

type Actor struct {
	ID             string         `json:"id"`
	Role           string         `json:"role"`
	ConsentContext map[string]any `json:"consent_context,omitempty"`
}

type Subject struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

type Geo struct {
	Lat          float64 `json:"lat"`
	Lng          float64 `json:"lng"`
	Country      string  `json:"country,omitempty"`
	Region       string  `json:"region,omitempty"`
	City         string  `json:"city,omitempty"`
	Neighborhood string  `json:"neighborhood,omitempty"`
}

type Proof struct {
	DeviceAttestation string `json:"device_attestation,omitempty"`
	CameraNonce       string `json:"camera_nonce,omitempty"`
	SensorHash        string `json:"sensor_hash,omitempty"`
}

// Event is the signed envelope. KeyID selects the producer's public key.
type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	KeyID     string          `json:"key_id"`
	Actor     Actor           `json:"actor"`
	Subject   Subject         `json:"subject"`
	Geo       *Geo            `json:"geo,omitempty"`
	Payload   json.RawMessage `json:"payload"`
	Proof     *Proof          `json:"proof,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Signature string          `json:"signature"`
}

// Parse strictly decodes and validates raw JSON. It does not check the signature.
func Parse(raw []byte, now time.Time) (Event, error) {
	var e Event
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return Event{}, fmt.Errorf("invalid json: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Event{}, errors.New("invalid json: trailing data")
	}
	return e, e.Validate(now)
}

func (e Event) Validate(now time.Time) error {
	switch {
	case !uuidRe.MatchString(e.ID):
		return errors.New("id must be a lowercase uuid")
	case !Types[e.Type]:
		return fmt.Errorf("unknown event type %q", e.Type)
	case !keyIDRe.MatchString(e.KeyID):
		return errors.New("key_id is invalid")
	case !uuidRe.MatchString(e.Actor.ID):
		return errors.New("actor.id must be a lowercase uuid")
	case !roles[e.Actor.Role]:
		return fmt.Errorf("unknown actor.role %q", e.Actor.Role)
	case !uuidRe.MatchString(e.Subject.ID):
		return errors.New("subject.id must be a lowercase uuid")
	case !subjectRe.MatchString(e.Subject.Type):
		return errors.New("subject.type is invalid")
	case len(e.Payload) == 0 || len(e.Payload) > MaxPayloadBytes:
		return fmt.Errorf("payload must be 1..%d bytes", MaxPayloadBytes)
	case e.Payload[0] != '{':
		return errors.New("payload must be a json object")
	case e.Timestamp.IsZero():
		return errors.New("timestamp is required")
	case e.Timestamp.After(now.Add(maxFutureSkew)):
		return errors.New("timestamp is in the future")
	case e.Signature == "":
		return errors.New("signature is required")
	}
	if g := e.Geo; g != nil && (g.Lat < -90 || g.Lat > 90 || g.Lng < -180 || g.Lng > 180) {
		return errors.New("geo coordinates out of range")
	}
	return nil
}

// Canonical returns the bytes that are signed: the event JSON without "signature",
// object keys sorted, no insignificant whitespace, numbers kept verbatim.
func Canonical(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("canonicalize: %w", err)
	}
	delete(m, "signature")
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, fmt.Errorf("canonicalize: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Sign returns the base64 ed25519 signature over Canonical(raw).
func Sign(priv ed25519.PrivateKey, raw []byte) (string, error) {
	c, err := Canonical(raw)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c)), nil
}

// NewUUID returns a random RFC 4122 v4 UUID in the lowercase form the log requires.
func NewUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// DeterministicID derives an event id from the business identity of what happened (for example the M-Pesa
// receipt of a payment), so delivering the same fact twice produces the same event id and the second is a
// no-op everywhere downstream. The result is a valid lowercase v4-shaped UUID.
func DeterministicID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p) // length-prefixed: ("ab","c") and ("a","bc") differ
	}
	b := h.Sum(nil)[:16]
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Option customises an event built by Build.
type Option func(*Event)

// WithID fixes the event id (see DeterministicID). The id must be a valid UUID.
func WithID(id string) Option { return func(e *Event) { e.ID = id } }

func WithGeo(g Geo) Option     { return func(e *Event) { e.Geo = &g } }
func WithProof(p Proof) Option { return func(e *Event) { e.Proof = &p } }

// Build creates a signed event and returns its id and wire bytes.
func Build(priv ed25519.PrivateKey, keyID, typ string, actor Actor, subject Subject, payload any, now time.Time, opts ...Option) (string, []byte, error) {
	p, err := json.Marshal(payload)
	if err != nil {
		return "", nil, fmt.Errorf("payload: %w", err)
	}
	e := Event{ID: NewUUID(), Type: typ, KeyID: keyID, Actor: actor, Subject: subject, Payload: p,
		Timestamp: now.UTC().Truncate(time.Millisecond), Signature: "pending"}
	for _, o := range opts {
		o(&e)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return "", nil, err
	}
	sig, err := Sign(priv, raw)
	if err != nil {
		return "", nil, err
	}
	e.Signature = sig
	raw, err = json.Marshal(e)
	return e.ID, raw, err
}

// Keyring maps key ids to producer public keys.
type Keyring map[string]ed25519.PublicKey

// ParseKeyring parses "id:base64pub,id2:base64pub".
func ParseKeyring(s string) (Keyring, error) {
	kr := Keyring{}
	for _, part := range strings.Split(s, ",") {
		id, b64, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok || !keyIDRe.MatchString(id) {
			return nil, fmt.Errorf("keyring entry %q must be id:base64pub", part)
		}
		pub, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("keyring entry %q has an invalid ed25519 public key", id)
		}
		kr[id] = ed25519.PublicKey(pub)
	}
	return kr, nil
}

var ErrBadSignature = errors.New("signature verification failed")

// Verify checks e.Signature against the canonical form of raw.
func (kr Keyring) Verify(e Event, raw []byte) error {
	pub, ok := kr[e.KeyID]
	if !ok {
		return ErrBadSignature
	}
	sig, err := base64.StdEncoding.DecodeString(e.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrBadSignature
	}
	c, err := Canonical(raw)
	if err != nil || !ed25519.Verify(pub, c, sig) {
		return ErrBadSignature
	}
	return nil
}

func set(vals ...string) map[string]bool {
	m := make(map[string]bool, len(vals))
	for _, v := range vals {
		m[v] = true
	}
	return m
}
