package etims

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "key-123", &http.Client{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var sample = SignRequest{
	TraderInvoiceNo: "INV/2026/0042", SellerPIN: "P051234567K", PaymentType: "MOBILE_MONEY",
	ConfirmedAt: time.Date(2026, 10, 18, 11, 30, 0, 0, time.UTC),
	Lines:       []Line{{ItemCode: "SOKO1A2B3C4D", ItemName: "Samsung TV 43 inch", Quantity: 1, UnitPrice: 34500, TaxRate: 16}},
}

func TestSignSendsTheSaleAndReadsTheReceipt(t *testing.T) {
	var got map[string]any
	var auth, method, path string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		auth, method, path = r.Header.Get("Authorization"), r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"invoice_no":42,"receipt_signature":"JVPGPLYGDJRSMXF2","qr_url":"https://etims.kra.go.ke/qr/x","internal_data":"2ASOSC"}`))
	})
	s, err := c.Sign(context.Background(), sample)
	if err != nil || s.InvoiceNo != "42" || s.ReceiptSignature != "JVPGPLYGDJRSMXF2" || s.QRURL != "https://etims.kra.go.ke/qr/x" || s.InternalData != "2ASOSC" {
		t.Fatalf("%+v %v", s, err)
	}
	if auth != "Bearer key-123" || method != "POST" || path != "/invoices/sign" {
		t.Fatalf("%q %s %s", auth, method, path)
	}
	if got["trader_invoice_no"] != "INV/2026/0042" || got["seller_pin"] != "P051234567K" || got["payment_type"] != "MOBILE_MONEY" ||
		got["confirmed_at"] != "2026-10-18T14:30:00+03:00" {
		t.Fatalf("body %v", got)
	}
	if _, has := got["customer_pin"]; has {
		t.Fatal("an absent customer PIN must be omitted, not sent empty")
	}
	line := got["lines"].([]any)[0].(map[string]any)
	if line["item_code"] != "SOKO1A2B3C4D" || line["quantity"] != float64(1) || line["unit_price"] != float64(34500) || line["tax_rate"] != float64(16) {
		t.Fatalf("line %v", line)
	}
}

func TestInvoiceNumberMayBeANumberOrAString(t *testing.T) {
	for _, body := range []string{`{"invoice_no":"INV-42","receipt_signature":"x"}`, `{"invoice_no":42}`} {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
		if s, err := c.Sign(context.Background(), sample); err != nil || s.InvoiceNo == "" {
			t.Errorf("%s: %+v %v", body, s, err)
		}
	}
}

func TestLookupFetchesByTraderNumber(t *testing.T) {
	var path string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"invoice_no":42,"receipt_signature":"SIG"}`))
	})
	s, err := c.Lookup(context.Background(), "INV/2026/0042")
	if err != nil || s.ReceiptSignature != "SIG" || path != "/invoices/INV%2F2026%2F0042" {
		t.Fatalf("%+v %v %q", s, err, path)
	}
}

func TestErrorAnswersAreClassified(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   Kind
	}{
		{"typed invalid data", 400, `{"error":{"type":"InvalidDataError","message":"PIN is invalid"}}`, InvalidData},
		{"typed connection", 502, `{"error":{"type":"ConnectionFailedError","message":"KRA unreachable"}}`, ConnectionFailed},
		{"typed timeout", 504, `{"error":{"type":"ResponseTimeoutError"}}`, ResponseTimeout},
		{"typed device", 403, `{"error":{"type":"DeviceError","message":"device not initialised"}}`, Device},
		{"typed request", 422, `{"error":{"type":"RequestError","message":"rejected by KRA"}}`, Request},
		{"typed duplicate", 409, `{"error":{"type":"DuplicateInvoiceError"}}`, Duplicate},
		{"type beats status", 500, `{"error":{"type":"InvalidDataError"}}`, InvalidData},
		{"409", 409, `{}`, Duplicate},
		{"400", 400, `nope`, InvalidData},
		{"422", 422, ``, InvalidData},
		{"401 is configuration", 401, `{}`, Device},
		{"403 is configuration", 403, `{}`, Device},
		{"429 retry", 429, `{}`, ConnectionFailed},
		{"502 refused before processing", 502, `{}`, ConnectionFailed},
		{"503 refused before processing", 503, `{}`, ConnectionFailed},
		{"500 may have reached KRA", 500, `{}`, ResponseTimeout},
		{"504 may have reached KRA", 504, `{}`, ResponseTimeout},
		{"anything else", 418, `{}`, Request},
	}
	for _, tc := range cases {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		})
		_, err := c.Sign(context.Background(), sample)
		var e *Error
		if !errors.As(err, &e) || e.Kind != tc.want || e.Status != tc.status || KindOf(err) != tc.want {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if (&Error{}).Error() == "" || KindOf(errors.New("x")) != 0 {
		t.Fatal("helpers")
	}
}

func TestOnlyConnectionFailuresAreRetryable(t *testing.T) {
	for k, want := range map[Kind]bool{ConnectionFailed: true, ResponseTimeout: false, InvalidData: false, Device: false, Request: false, Duplicate: false} {
		if k.Retryable() != want || k.String() == "" {
			t.Errorf("%v", k)
		}
	}
}

func TestAnUnreadableSuccessIsTreatedAsUncertainNotAsFailure(t *testing.T) {
	for _, body := range []string{``, `not json`, `{}`, `{"invoice_no":""}`} {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
		if _, err := c.Sign(context.Background(), sample); KindOf(err) != ResponseTimeout {
			t.Errorf("%q: %v (the integrator said yes; the invoice may be signed, so it must not be retried blindly)", body, err)
		}
	}
}

func TestAnErrorBeforeTheRequestIsSentIsSafeToRetry(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close() // nothing is listening
	c, _ := New("http://"+addr, "k", &http.Client{Timeout: time.Second})
	if _, err := c.Sign(context.Background(), sample); KindOf(err) != ConnectionFailed {
		t.Fatalf("%v", err)
	}
}

func TestNoAnswerAfterTheRequestWasSentIsUncertain(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(600 * time.Millisecond)
	})
	c.HTTP = &http.Client{Timeout: 200 * time.Millisecond}
	if _, err := c.Sign(context.Background(), sample); KindOf(err) != ResponseTimeout {
		t.Fatalf("a timeout after sending must be uncertain: %v", err)
	}
	c2 := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close() // the connection drops after the request arrived
	})
	if _, err := c2.Sign(context.Background(), sample); KindOf(err) != ResponseTimeout {
		t.Fatalf("a dropped connection after sending must be uncertain: %v", err)
	}
}

func TestErrorsNeverEchoTheKeyOrABigBody(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"type":"InvalidDataError","message":"` + strings.Repeat("x", 1000) + `"}}`))
	})
	_, err := c.Sign(context.Background(), sample)
	if err == nil || strings.Contains(err.Error(), "key-123") || len(err.Error()) > 300 {
		t.Fatalf("%v", err)
	}
}

func TestNewAndFromEnvValidateConfiguration(t *testing.T) {
	for name, tc := range map[string][2]string{
		"not a url": {"nope", "k"}, "http remote": {"http://integrator.example.com", "k"},
		"no host": {"https:///x", "k"}, "no key": {"https://integrator.example.com", " "},
	} {
		if _, err := New(tc[0], tc[1], http.DefaultClient); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for _, ok := range []string{"https://integrator.example.com/api/", "http://localhost:9000", "http://127.0.0.1:9000"} {
		if c, err := New(ok, "k", http.DefaultClient); err != nil || strings.HasSuffix(c.URL, "/") {
			t.Errorf("%s: %v", ok, err)
		}
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if c, err := FromEnv(env(nil), nil); c != nil || err != nil {
		t.Fatalf("unset means off: %v %v", c, err)
	}
	if _, err := FromEnv(env(map[string]string{"ETIMS_INTEGRATOR_URL": "https://x.example"}), nil); err == nil {
		t.Fatal("a url without a key accepted")
	}
	if _, err := FromEnv(env(map[string]string{"ETIMS_INTEGRATOR_API_KEY": "k"}), nil); err == nil {
		t.Fatal("a key without a url accepted")
	}
	if c, err := FromEnv(env(map[string]string{"ETIMS_INTEGRATOR_URL": "https://x.example", "ETIMS_INTEGRATOR_API_KEY": "k"}), http.DefaultClient); err != nil || c == nil {
		t.Fatalf("%v", err)
	}
}
