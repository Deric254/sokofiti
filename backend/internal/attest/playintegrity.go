package attest

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	playScope    = "https://www.googleapis.com/auth/playintegrity"
	playEndpoint = "https://playintegrity.googleapis.com"
	maxTokenAge  = 10 * time.Minute
)

// ServiceAccount is the relevant part of a Google service-account JSON key.
type ServiceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

// PlayIntegrity verifies Google Play Integrity tokens by asking Google to decode them.
// It requires: the app is the genuine Play-recognised build, the signing certificate matches,
// and the device meets full device integrity (not merely basic).
type PlayIntegrity struct {
	PackageName string
	CertSHA256  string // base64url SHA-256 of the app signing certificate; empty disables the check
	Account     ServiceAccount
	Endpoint    string // defaults to Google's
	Client      *http.Client
	Now         func() time.Time

	mu       sync.Mutex
	key      *rsa.PrivateKey
	access   string
	accessTo time.Time
}

func (p *PlayIntegrity) client() *http.Client {
	if p.Client != nil {
		return p.Client
	}
	return &http.Client{Timeout: 8 * time.Second}
}

// Init parses the private key; call once at startup so misconfiguration fails fast.
func (p *PlayIntegrity) Init() error {
	block, _ := pem.Decode([]byte(p.Account.PrivateKey))
	if block == nil {
		return errors.New("play integrity: service account private_key is not PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("play integrity: private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok || p.Account.ClientEmail == "" || p.Account.TokenURI == "" || p.PackageName == "" {
		return errors.New("play integrity: incomplete service account or package name")
	}
	p.key = rk
	return nil
}

func (p *PlayIntegrity) accessToken(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.Now()
	if p.access != "" && now.Before(p.accessTo) {
		return p.access, nil
	}
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	signing := enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + enc(map[string]any{
		"iss": p.Account.ClientEmail, "scope": playScope, "aud": p.Account.TokenURI,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion": {signing + "." + base64.RawURLEncoding.EncodeToString(sig)}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.Account.TokenURI, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("play integrity oauth: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out) != nil || out.AccessToken == "" {
		return "", fmt.Errorf("play integrity oauth: status %d", resp.StatusCode)
	}
	p.access, p.accessTo = out.AccessToken, now.Add(time.Duration(out.ExpiresIn-60)*time.Second)
	return p.access, nil
}

type playPayload struct {
	TokenPayloadExternal struct {
		RequestDetails struct {
			RequestPackageName string `json:"requestPackageName"`
			Nonce              string `json:"nonce"`
			RequestHash        string `json:"requestHash"`
			TimestampMillis    string `json:"timestampMillis"`
		} `json:"requestDetails"`
		AppIntegrity struct {
			Verdict     string   `json:"appRecognitionVerdict"`
			PackageName string   `json:"packageName"`
			CertDigests []string `json:"certificateSha256Digest"`
		} `json:"appIntegrity"`
		DeviceIntegrity struct {
			Verdicts []string `json:"deviceRecognitionVerdict"`
		} `json:"deviceIntegrity"`
	} `json:"tokenPayloadExternal"`
}

// Verify decodes the token with Google and applies the policy. binding is Binding(); the device
// supplied it either as requestHash (hex) or as the classic nonce (BindingNonce form).
func (p *PlayIntegrity) Verify(ctx context.Context, token, binding string) (Verdict, error) {
	if len(token) < 16 || len(token) > 16<<10 {
		return Verdict{}, ErrRejected
	}
	access, err := p.accessToken(ctx)
	if err != nil {
		return Verdict{}, err
	}
	endpoint := p.Endpoint
	if endpoint == "" {
		endpoint = playEndpoint
	}
	body, _ := json.Marshal(map[string]string{"integrity_token": token})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		endpoint+"/v1/"+url.PathEscape(p.PackageName)+":decodeIntegrityToken", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client().Do(req)
	if err != nil {
		return Verdict{}, fmt.Errorf("play integrity decode: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusBadRequest:
		return Verdict{}, ErrRejected // Google could not decode it: malformed, expired or forged
	case resp.StatusCode != 200:
		return Verdict{}, fmt.Errorf("play integrity decode: status %d", resp.StatusCode)
	}
	var pl playPayload
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&pl); err != nil {
		return Verdict{}, fmt.Errorf("play integrity decode: %w", err)
	}
	t := pl.TokenPayloadExternal
	issued, _ := strconv.ParseInt(t.RequestDetails.TimestampMillis, 10, 64)
	age := p.Now().Sub(time.UnixMilli(issued))

	bound := t.RequestDetails.RequestHash == binding || t.RequestDetails.Nonce == bindingToNonce(binding)
	switch {
	case !bound,
		t.RequestDetails.RequestPackageName != p.PackageName,
		t.AppIntegrity.PackageName != p.PackageName,
		t.AppIntegrity.Verdict != "PLAY_RECOGNIZED",
		!slices.Contains(t.DeviceIntegrity.Verdicts, "MEETS_DEVICE_INTEGRITY"),
		p.CertSHA256 != "" && !slices.Contains(t.AppIntegrity.CertDigests, p.CertSHA256),
		age > maxTokenAge, age < -time.Minute:
		return Verdict{}, ErrRejected
	}
	return Verdict{Provider: "play_integrity", TokenSHA256: tokenHash(token),
		Device: "MEETS_DEVICE_INTEGRITY", App: "PLAY_RECOGNIZED"}, nil
}

// bindingToNonce converts the hex Binding into the classic-API nonce form.
func bindingToNonce(bindingHex string) string {
	raw := make([]byte, len(bindingHex)/2)
	if _, err := hexDecode(raw, bindingHex); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}
