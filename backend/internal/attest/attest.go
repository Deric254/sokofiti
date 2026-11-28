// Package attest verifies that a capture came from a genuine, unmodified app on a genuine device.
package attest

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
)

// ErrRejected means the attestation is invalid; any other error means the check could not be performed.
var ErrRejected = errors.New("attestation rejected")

// Verdict is the audit summary stored in the proof chain. It never contains the raw token.
type Verdict struct {
	Provider    string `json:"provider"`
	TokenSHA256 string `json:"token_sha256"`
	Device      string `json:"device,omitempty"`
	App         string `json:"app,omitempty"`
}

// Verifier checks an attestation token against the binding the server computed for this capture.
type Verifier interface {
	Verify(ctx context.Context, token, binding string) (Verdict, error)
}

// Binding is what the device must bind into its attestation request, so a token cannot be
// replayed for another nonce or another image: hex(SHA-256(nonce ":" sensor_hash)).
func Binding(nonce, sensorHash string) string {
	h := sha256.Sum256([]byte(nonce + ":" + sensorHash))
	return hex.EncodeToString(h[:])
}

// BindingNonce is Binding in the form Google's classic Play Integrity API requires
// (URL-safe base64 without padding, 16-500 bytes decoded).
func BindingNonce(nonce, sensorHash string) string {
	h := sha256.Sum256([]byte(nonce + ":" + sensorHash))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Dev accepts the token "dev-attestation:<binding>". DEVELOPMENT AND CI ONLY: it proves nothing
// about the device. The API refuses to start with it in production.
type Dev struct{}

func (Dev) Verify(_ context.Context, token, binding string) (Verdict, error) {
	want := "dev-attestation:" + binding
	if subtle.ConstantTimeCompare([]byte(token), []byte(want)) != 1 {
		return Verdict{}, ErrRejected
	}
	return Verdict{Provider: "dev", TokenSHA256: tokenHash(token)}, nil
}

func hexDecode(dst []byte, s string) (int, error) { return hex.Decode(dst, []byte(s)) }
