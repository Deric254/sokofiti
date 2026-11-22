// Package mpesa is a small client for the Safaricom Daraja API: M-Pesa Express (STK Push) to charge a
// customer's phone, and the STK Push query to ask what became of a charge.
//
// Daraja has no idempotency key, so callers must never send the same charge twice; and its sandbox
// allows only a few requests a minute, so a 429 is retried with backoff before it is reported.
package mpesa

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	sandboxBase    = "https://sandbox.safaricom.co.ke"
	productionBase = "https://api.safaricom.co.ke"
	maxBody        = 64 << 10
)

// Config holds the credentials from the Daraja portal. CallbackURL is where Safaricom posts the result
// of each STK Push; it must be public and, in production, https.
type Config struct {
	Env            string // "sandbox" or "production"
	ConsumerKey    string
	ConsumerSecret string
	Passkey        string
	Shortcode      string
	CallbackURL    string
	// C2BConfirmationURL and C2BValidationURL are where Safaricom reports customer payments to a till; see RegisterC2B.
	C2BConfirmationURL string
	C2BValidationURL   string
}

// RateLimitedError means Daraja answered 429 on every attempt.
type RateLimitedError struct{ RetryAfter time.Duration }

func (e *RateLimitedError) Error() string { return "m-pesa rate limit reached" }

// APIError is an error answer from Daraja. Message is Safaricom's own text, never our credentials.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("m-pesa error: http %d code %q: %s", e.Status, e.Code, e.Message)
}

type Client struct {
	cfg  Config
	base string
	HTTP *http.Client
	Now  func() time.Time
	// Sleep waits between retries; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error

	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

// New validates the configuration. Production demands an https callback and a numeric shortcode.
func New(cfg Config, hc *http.Client, now func() time.Time) (*Client, error) {
	c := &Client{cfg: cfg, HTTP: hc, Now: now, Sleep: sleep}
	switch cfg.Env {
	case "sandbox":
		c.base = sandboxBase
	case "production":
		c.base = productionBase
	default:
		return nil, errors.New(`mpesa: MPESA_ENV must be "sandbox" or "production"`)
	}
	for name, v := range map[string]string{"consumer key": cfg.ConsumerKey, "consumer secret": cfg.ConsumerSecret, "passkey": cfg.Passkey, "callback url": cfg.CallbackURL} {
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("mpesa: %s is required", name)
		}
	}
	if _, err := strconv.ParseUint(cfg.Shortcode, 10, 32); err != nil {
		return nil, errors.New("mpesa: shortcode must be numeric")
	}
	u, err := url.Parse(cfg.CallbackURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && cfg.Env == "sandbox")) {
		return nil, errors.New("mpesa: callback url must be https (http is tolerated only in the sandbox)")
	}
	return c, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// stamp is the timestamp Daraja wants, in Nairobi time (UTC+3, no daylight saving).
func (c *Client) stamp() string {
	return c.Now().In(time.FixedZone("EAT", 3*3600)).Format("20060102150405")
}

func (c *Client) password(stamp string) string {
	return base64.StdEncoding.EncodeToString([]byte(c.cfg.Shortcode + c.cfg.Passkey + stamp))
}

func (c *Client) accessToken(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.token != "" && c.Now().Before(c.tokenExp) {
		return c.token, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/oauth/v1/generate?grant_type=client_credentials", nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(c.cfg.ConsumerKey, c.cfg.ConsumerSecret)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("mpesa token: %w", redact(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK {
		return "", &APIError{Status: resp.StatusCode, Message: "could not obtain an access token"}
	}
	var out struct {
		Token   string `json:"access_token"`
		Expires string `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", errors.New("mpesa token: unexpected response")
	}
	secs, err := strconv.Atoi(out.Expires)
	if err != nil || secs < 120 {
		secs = 120
	}
	c.token, c.tokenExp = out.Token, c.Now().Add(time.Duration(secs-60)*time.Second)
	return c.token, nil
}

// redact keeps a transport error from carrying the request URL's query or anything credential-like.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

// call POSTs a JSON body with a bearer token, refreshing the token once on 401 and retrying 429 with
// backoff. It returns the status and body of the final answer.
func (c *Client) call(ctx context.Context, path string, payload any) (int, []byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	backoff, refreshed := 500*time.Millisecond, false
	for attempt := 0; ; attempt++ {
		tok, err := c.accessToken(ctx, false)
		if err != nil {
			return 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("mpesa request: %w", redact(err))
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusUnauthorized && !refreshed:
			refreshed = true
			if _, err := c.accessToken(ctx, true); err != nil {
				return 0, nil, err
			}
		case resp.StatusCode == http.StatusTooManyRequests:
			if attempt >= 2 {
				return 0, nil, &RateLimitedError{RetryAfter: backoff}
			}
			if err := c.Sleep(ctx, backoff); err != nil {
				return 0, nil, err
			}
			backoff *= 2
		default:
			return resp.StatusCode, body, nil
		}
	}
}

// STKRequest charges a customer. Amount is whole shillings; MSISDN is 254XXXXXXXXX.
type STKRequest struct {
	Amount      int
	MSISDN      string
	Reference   string // shown to the customer, at most 12 characters
	Description string // at most 13 characters
}

type STKResponse struct{ MerchantRequestID, CheckoutRequestID string }

func apiError(status int, body []byte) *APIError {
	var e struct {
		ErrorCode           string `json:"errorCode"`
		ErrorMessage        string `json:"errorMessage"`
		ResponseCode        string `json:"ResponseCode"`
		ResponseDescription string `json:"ResponseDescription"`
	}
	_ = json.Unmarshal(body, &e)
	code, msg := e.ErrorCode, e.ErrorMessage
	if code == "" {
		code, msg = e.ResponseCode, e.ResponseDescription
	}
	if utf8.RuneCountInString(msg) > 200 {
		msg = string([]rune(msg)[:200])
	}
	return &APIError{Status: status, Code: code, Message: msg}
}

// STKPush asks Safaricom to show the customer a payment prompt. Success means the prompt was sent, not
// that the customer paid: the outcome arrives at the callback URL.
func (c *Client) STKPush(ctx context.Context, r STKRequest) (STKResponse, error) {
	if r.Amount < 1 || !strings.HasPrefix(r.MSISDN, "254") || len(r.MSISDN) != 12 {
		return STKResponse{}, errors.New("mpesa: amount must be at least 1 shilling and msisdn 254XXXXXXXXX")
	}
	stamp := c.stamp()
	status, body, err := c.call(ctx, "/mpesa/stkpush/v1/processrequest", map[string]any{
		"BusinessShortCode": c.cfg.Shortcode, "Password": c.password(stamp), "Timestamp": stamp,
		"TransactionType": "CustomerPayBillOnline", "Amount": r.Amount, "PartyA": r.MSISDN, "PartyB": c.cfg.Shortcode,
		"PhoneNumber": r.MSISDN, "CallBackURL": c.cfg.CallbackURL,
		"AccountReference": truncate(r.Reference, 12), "TransactionDesc": truncate(r.Description, 13),
	})
	if err != nil {
		return STKResponse{}, err
	}
	var out struct {
		MerchantRequestID string `json:"MerchantRequestID"`
		CheckoutRequestID string `json:"CheckoutRequestID"`
		ResponseCode      string `json:"ResponseCode"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &out) != nil || out.ResponseCode != "0" || out.CheckoutRequestID == "" {
		return STKResponse{}, apiError(status, body)
	}
	return STKResponse{MerchantRequestID: out.MerchantRequestID, CheckoutRequestID: out.CheckoutRequestID}, nil
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// QueryResult is what Safaricom says became of a charge. Final is false while it is still being
// processed; Code is then meaningless. Code 0 is success; anything else is a final failure (for example
// 1032 cancelled by the customer, 1 insufficient funds, 2001 wrong PIN, 1037 prompt timed out).
type QueryResult struct {
	Final bool
	Code  int
	Desc  string
}

// STKQuery asks for the outcome of a charge. A charge queried too early is reported as not final
// rather than failed: Daraja answers "being processed" with an error status, not a result code.
func (c *Client) STKQuery(ctx context.Context, checkoutRequestID string) (QueryResult, error) {
	stamp := c.stamp()
	status, body, err := c.call(ctx, "/mpesa/stkpushquery/v1/query", map[string]any{
		"BusinessShortCode": c.cfg.Shortcode, "Password": c.password(stamp), "Timestamp": stamp, "CheckoutRequestID": checkoutRequestID,
	})
	if err != nil {
		return QueryResult{}, err
	}
	var out struct {
		ResponseCode string `json:"ResponseCode"`
		ResultCode   string `json:"ResultCode"`
		ResultDesc   string `json:"ResultDesc"`
		ErrorCode    string `json:"errorCode"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return QueryResult{}, apiError(status, body)
	}
	if out.ErrorCode == "500.001.1001" { // "The transaction is being processed"
		return QueryResult{}, nil
	}
	code, cerr := strconv.Atoi(out.ResultCode)
	if status != http.StatusOK || out.ResponseCode != "0" || cerr != nil {
		return QueryResult{}, apiError(status, body)
	}
	return QueryResult{Final: true, Code: code, Desc: truncate(out.ResultDesc, 200)}, nil
}

// RegisterC2B tells Safaricom where to send payments made to the given till or paybill: the confirmation URL
// (every completed payment) and the validation URL. ResponseType "Completed" means a payment goes through
// even if the validation URL cannot be reached. It must be run once per shortcode, by the holder of that
// shortcode's Daraja app, and again if the URLs change.
func (c *Client) RegisterC2B(ctx context.Context, shortcode string) error {
	if c.cfg.C2BConfirmationURL == "" || c.cfg.C2BValidationURL == "" {
		return errors.New("mpesa: the C2B URLs are not configured")
	}
	if _, err := strconv.ParseUint(shortcode, 10, 32); err != nil {
		return errors.New("mpesa: shortcode must be numeric")
	}
	status, body, err := c.call(ctx, "/mpesa/c2b/v2/registerurl", map[string]any{
		"ShortCode": shortcode, "ResponseType": "Completed",
		"ConfirmationURL": c.cfg.C2BConfirmationURL, "ValidationURL": c.cfg.C2BValidationURL,
	})
	if err != nil {
		return err
	}
	var out struct {
		ResponseCode string `json:"ResponseCode"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &out) != nil || out.ResponseCode != "0" {
		return apiError(status, body)
	}
	return nil
}
