// Package etims talks to a KRA-approved eTIMS integrator that offers an OSCU-style REST API: send a sale,
// get back a signed invoice (number, receipt signature, QR link). SokoFiti never talks to KRA itself.
//
// The integrator has not been chosen yet, so this follows the generic pattern in the project's eTIMS notes
// (POST an invoice to sign, GET one back by its trader number) and puts everything integrator-specific in
// one place: the request and response shapes below, and classify, which maps answers to the five failure
// kinds the notes name. Expect to adjust those for the integrator that is picked.
package etims

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"
)

const maxBody = 64 << 10

// Kind says what a failure means for what to do next (spec ETIMS_INTEGRATION 3.3).
type Kind int

const (
	// ConnectionFailed: the integrator never received the invoice. Safe to retry with backoff.
	ConnectionFailed Kind = iota + 1
	// ResponseTimeout: the invoice was sent and there was no answer, so it may or may not have been signed.
	// Never retried blindly: it is re-sent once, unchanged, and a duplicate answer means it was already signed.
	ResponseTimeout
	// InvalidData: the data breaks a KRA rule. Retrying cannot help; the data must be fixed.
	InvalidData
	// Device: the integrator account or device is not set up (bad key, no device). A configuration problem.
	Device
	// Request: KRA rejected the content. Retrying cannot help.
	Request
	// Duplicate: the integrator already holds an invoice with this trader number.
	Duplicate
)

func (k Kind) String() string {
	return [...]string{"", "ConnectionFailed", "ResponseTimeout", "InvalidData", "Device", "Request", "Duplicate"}[k]
}

// Retryable reports whether the same invoice may be sent again straight away.
func (k Kind) Retryable() bool { return k == ConnectionFailed }

// Error is a failed call, classified.
type Error struct {
	Kind    Kind
	Status  int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("etims %s (http %d): %s", e.Kind, e.Status, e.Message)
}

// KindOf returns the failure kind of err, or 0 if it is not an *Error.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// Line is one item sold. UnitPrice is in shillings and includes tax; TaxRate is a percentage.
type Line struct {
	ItemCode  string  `json:"item_code"`
	ItemName  string  `json:"item_name"`
	Quantity  int     `json:"quantity"`
	UnitPrice float64 `json:"unit_price"`
	TaxRate   float64 `json:"tax_rate"`
}

// SignRequest is a sale to be signed.
type SignRequest struct {
	TraderInvoiceNo string    `json:"trader_invoice_no"`
	SellerPIN       string    `json:"seller_pin"`
	ConfirmedAt     time.Time `json:"-"`
	CustomerPIN     string    `json:"customer_pin,omitempty"`
	PaymentType     string    `json:"payment_type"`
	Lines           []Line    `json:"lines"`
}

// Signed is a signed invoice. InvoiceNo is the number KRA's sequence gave it.
type Signed struct {
	InvoiceNo        string
	ReceiptSignature string
	QRURL            string
	InternalData     string
}

type Client struct {
	URL    string // the integrator's base URL
	APIKey string
	HTTP   *http.Client
}

// New checks the configuration. The key travels as a bearer token, so the URL must be https (http is
// accepted for localhost, for tests and a local sandbox).
func New(baseURL, apiKey string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return nil, errors.New("etims: ETIMS_INTEGRATOR_URL must be a URL")
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, errors.New("etims: ETIMS_INTEGRATOR_URL must be https")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("etims: ETIMS_INTEGRATOR_API_KEY is required")
	}
	return &Client{URL: strings.TrimRight(baseURL, "/"), APIKey: apiKey, HTTP: hc}, nil
}

// FromEnv builds the client from ETIMS_INTEGRATOR_URL and ETIMS_INTEGRATOR_API_KEY. Neither set means
// invoicing is off (nil, nil); one without the other is an error.
func FromEnv(getenv func(string) string, hc *http.Client) (*Client, error) {
	u, k := strings.TrimSpace(getenv("ETIMS_INTEGRATOR_URL")), strings.TrimSpace(getenv("ETIMS_INTEGRATOR_API_KEY"))
	if u == "" && k == "" {
		return nil, nil
	}
	if u == "" || k == "" {
		return nil, errors.New("etims: set both ETIMS_INTEGRATOR_URL and ETIMS_INTEGRATOR_API_KEY")
	}
	return New(u, k, hc)
}

// Sign sends a sale to be signed.
func (c *Client) Sign(ctx context.Context, r SignRequest) (Signed, error) {
	body, err := json.Marshal(struct {
		SignRequest
		ConfirmedAt string `json:"confirmed_at"`
	}{r, r.ConfirmedAt.In(time.FixedZone("EAT", 3*3600)).Format(time.RFC3339)})
	if err != nil {
		return Signed{}, err
	}
	return c.do(ctx, http.MethodPost, "/invoices/sign", body)
}

// Lookup fetches an invoice the integrator already holds, by the trader number it was sent under. It is
// how the receipt is recovered after a Duplicate answer.
func (c *Client) Lookup(ctx context.Context, traderInvoiceNo string) (Signed, error) {
	return c.do(ctx, http.MethodGet, "/invoices/"+url.PathEscape(traderInvoiceNo), nil)
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (Signed, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, rd)
	if err != nil {
		return Signed{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Whether the request was fully written decides what a transport error means: if it never was, the
	// integrator cannot have the invoice and retrying is safe; if it was, we cannot know.
	wrote := false
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteRequest: func(i httptrace.WroteRequestInfo) { wrote = i.Err == nil },
	}))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		if !wrote {
			return Signed{}, &Error{Kind: ConnectionFailed, Message: "could not reach the integrator"}
		}
		return Signed{}, &Error{Kind: ResponseTimeout, Message: "no answer from the integrator"}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return Signed{}, &Error{Kind: ResponseTimeout, Status: resp.StatusCode, Message: "the answer was cut off"}
	}
	return parse(resp.StatusCode, raw)
}

// parse turns an integrator answer into a signed invoice or a classified error.
func parse(status int, raw []byte) (Signed, error) {
	if status == http.StatusOK || status == http.StatusCreated {
		var out struct {
			InvoiceNo        json.RawMessage `json:"invoice_no"`
			ReceiptSignature string          `json:"receipt_signature"`
			QRURL            string          `json:"qr_url"`
			InternalData     string          `json:"internal_data"`
		}
		no := ""
		if err := json.Unmarshal(raw, &out); err == nil {
			var n json.Number
			var str string
			switch {
			case json.Unmarshal(out.InvoiceNo, &str) == nil:
				no = strings.TrimSpace(str)
			case json.Unmarshal(out.InvoiceNo, &n) == nil:
				no = n.String()
			}
		}
		if no == "" {
			// the integrator said yes but we cannot read it: the invoice may well be signed
			return Signed{}, &Error{Kind: ResponseTimeout, Status: status, Message: "the answer could not be read"}
		}
		return Signed{InvoiceNo: no, ReceiptSignature: out.ReceiptSignature, QRURL: out.QRURL, InternalData: out.InternalData}, nil
	}
	return Signed{}, classify(status, raw)
}

// classify maps an error answer to a failure kind. The integrator's own error type, when it sends one
// ({"error":{"type":"InvalidDataError","message":"..."}}), wins; otherwise the HTTP status decides.
func classify(status int, raw []byte) *Error {
	var env struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	msg := env.Error.Message
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:200])
	}
	e := &Error{Status: status, Message: msg}
	switch env.Error.Type {
	case "InvalidDataError":
		e.Kind = InvalidData
	case "ConnectionFailedError":
		e.Kind = ConnectionFailed
	case "ResponseTimeoutError":
		e.Kind = ResponseTimeout
	case "DeviceError":
		e.Kind = Device
	case "RequestError":
		e.Kind = Request
	case "DuplicateInvoiceError":
		e.Kind = Duplicate
	}
	if e.Kind != 0 {
		return e
	}
	switch {
	case status == http.StatusConflict:
		e.Kind = Duplicate
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		e.Kind = InvalidData
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Kind = Device
	case status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests:
		e.Kind = ConnectionFailed // refused before processing
	case status >= 500: // 500, 504: it may have got as far as KRA
		e.Kind = ResponseTimeout
	default:
		e.Kind = Request
	}
	if e.Message == "" {
		e.Message = http.StatusText(status)
	}
	return e
}
