package mpesa

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var fixed = time.Date(2026, 11, 21, 21, 30, 5, 0, time.UTC) // 2026-11-22 00:30:05 in Nairobi

type daraja struct {
	srv       *httptest.Server
	tokens    atomic.Int32
	pushes    atomic.Int32
	queries   atomic.Int32
	lastPush  map[string]any
	pushReply func(n int32) (int, string)
	queryBody func() (int, string)
	authSeen  string
}

func newDaraja(t *testing.T) (*daraja, *Client) {
	t.Helper()
	d := &daraja{}
	d.pushReply = func(int32) (int, string) {
		return 200, `{"MerchantRequestID":"mr-1","CheckoutRequestID":"ws_CO_1","ResponseCode":"0","ResponseDescription":"Success"}`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/v1/generate", func(w http.ResponseWriter, r *http.Request) {
		n := d.tokens.Add(1)
		u, p, ok := r.BasicAuth()
		if !ok || u != "key" || p != "secret" || r.URL.Query().Get("grant_type") != "client_credentials" {
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok-` + string(rune('0'+n)) + `","expires_in":"3599"}`))
	})
	mux.HandleFunc("/mpesa/stkpush/v1/processrequest", func(w http.ResponseWriter, r *http.Request) {
		d.authSeen = r.Header.Get("Authorization")
		n := d.pushes.Add(1)
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &d.lastPush)
		status, body := d.pushReply(n)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/mpesa/stkpushquery/v1/query", func(w http.ResponseWriter, r *http.Request) {
		d.queries.Add(1)
		status, body := d.queryBody()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	d.srv = httptest.NewServer(mux)
	t.Cleanup(d.srv.Close)
	c, err := New(Config{Env: "sandbox", ConsumerKey: "key", ConsumerSecret: "secret", Passkey: "pass", Shortcode: "174379",
		CallbackURL: "https://api.example.com/v1/payments/mpesa/callback/s3cret"}, d.srv.Client(), func() time.Time { return fixed })
	if err != nil {
		t.Fatal(err)
	}
	c.base = d.srv.URL
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	return d, c
}

func TestSTKPushSendsExactlyWhatDarajaExpects(t *testing.T) {
	d, c := newDaraja(t)
	r, err := c.STKPush(context.Background(), STKRequest{Amount: 500, MSISDN: "254708374149", Reference: "SokoFitiWalletTopup", Description: "Wallet top-up long"})
	if err != nil || r.CheckoutRequestID != "ws_CO_1" || r.MerchantRequestID != "mr-1" {
		t.Fatalf("%+v %v", r, err)
	}
	want := base64.StdEncoding.EncodeToString([]byte("174379" + "pass" + "20261122003005"))
	p := d.lastPush
	if p["Timestamp"] != "20261122003005" || p["Password"] != want {
		t.Fatalf("timestamp/password: %v %v (want Nairobi time and base64(shortcode+passkey+timestamp))", p["Timestamp"], p["Password"])
	}
	if p["Amount"] != float64(500) || p["PartyA"] != "254708374149" || p["PhoneNumber"] != "254708374149" || p["PartyB"] != "174379" ||
		p["BusinessShortCode"] != "174379" || p["TransactionType"] != "CustomerPayBillOnline" ||
		p["CallBackURL"] != "https://api.example.com/v1/payments/mpesa/callback/s3cret" {
		t.Fatalf("body: %v", p)
	}
	if len(p["AccountReference"].(string)) != 12 || len([]rune(p["TransactionDesc"].(string))) != 13 {
		t.Fatalf("reference and description must be cut to Daraja's limits: %v %v", p["AccountReference"], p["TransactionDesc"])
	}
	if d.authSeen != "Bearer tok-1" {
		t.Fatalf("auth header %q", d.authSeen)
	}
}

func TestTokenIsCachedUntilItExpires(t *testing.T) {
	d, c := newDaraja(t)
	now := fixed
	c.Now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"}); err != nil {
			t.Fatal(err)
		}
	}
	if d.tokens.Load() != 1 {
		t.Fatalf("%d token requests for 3 pushes", d.tokens.Load())
	}
	now = fixed.Add(3600 * time.Second)
	if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"}); err != nil || d.tokens.Load() != 2 {
		t.Fatalf("expired token not renewed: %v %d", err, d.tokens.Load())
	}
}

func TestAnExpiredTokenIsRefreshedOnceOn401(t *testing.T) {
	d, c := newDaraja(t)
	d.pushReply = func(n int32) (int, string) {
		if n == 1 {
			return 401, `{"errorCode":"404.001.03","errorMessage":"Invalid Access Token"}`
		}
		return 200, `{"MerchantRequestID":"m","CheckoutRequestID":"c","ResponseCode":"0"}`
	}
	if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"}); err != nil {
		t.Fatal(err)
	}
	if d.tokens.Load() != 2 || d.pushes.Load() != 2 {
		t.Fatalf("tokens=%d pushes=%d", d.tokens.Load(), d.pushes.Load())
	}
	d.pushReply = func(int32) (int, string) {
		return 401, `{"errorCode":"404.001.03","errorMessage":"Invalid Access Token"}`
	}
	var ae *APIError
	if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"}); !errors.As(err, &ae) || ae.Status != 401 {
		t.Fatalf("a second 401 must be reported, not looped on: %v", err)
	}
}

func TestRateLimitIsRetriedWithBackoffThenReported(t *testing.T) {
	d, c := newDaraja(t)
	var waits []time.Duration
	c.Sleep = func(_ context.Context, w time.Duration) error { waits = append(waits, w); return nil }
	d.pushReply = func(n int32) (int, string) {
		if n < 3 {
			return 429, `{}`
		}
		return 200, `{"MerchantRequestID":"m","CheckoutRequestID":"c","ResponseCode":"0"}`
	}
	if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"}); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 2 || waits[1] != 2*waits[0] {
		t.Fatalf("backoff: %v", waits)
	}
	d.pushes.Store(0)
	d.pushReply = func(int32) (int, string) { return 429, `{}` }
	var rl *RateLimitedError
	if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"}); !errors.As(err, &rl) || d.pushes.Load() != 3 {
		t.Fatalf("err=%v attempts=%d", err, d.pushes.Load())
	}
}

func TestRejectionsBecomeAPIErrors(t *testing.T) {
	d, c := newDaraja(t)
	for name, tc := range map[string]struct {
		status int
		body   string
		code   string
	}{
		"bad request":    {400, `{"requestId":"x","errorCode":"400.002.02","errorMessage":"Bad Request - Invalid PhoneNumber"}`, "400.002.02"},
		"response code":  {200, `{"ResponseCode":"1","ResponseDescription":"Rejected"}`, "1"},
		"no checkout id": {200, `{"ResponseCode":"0"}`, "0"},
		"not json":       {502, `<html>bad gateway</html>`, ""},
		"server error":   {500, `{"errorCode":"500.003.1001","errorMessage":"Internal Server Error"}`, "500.003.1001"},
	} {
		d.pushReply = func(int32) (int, string) { return tc.status, tc.body }
		var ae *APIError
		if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"}); !errors.As(err, &ae) || ae.Code != tc.code {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := c.STKPush(context.Background(), STKRequest{Amount: 0, MSISDN: "254708374149"}); err == nil {
		t.Error("zero amount sent")
	}
	if _, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "0708374149"}); err == nil {
		t.Error("local-format number sent")
	}
}

func TestErrorsNeverCarryCredentials(t *testing.T) {
	d, c := newDaraja(t)
	d.srv.Close() // transport failure
	_, err := c.STKPush(context.Background(), STKRequest{Amount: 1, MSISDN: "254708374149"})
	if err == nil {
		t.Fatal("expected a transport error")
	}
	for _, secret := range []string{"secret", "pass", "key:", "174379pass"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
}

func TestQueryReportsFinalAndPendingOutcomes(t *testing.T) {
	d, c := newDaraja(t)
	cases := []struct {
		name   string
		status int
		body   string
		want   QueryResult
	}{
		{"paid", 200, `{"ResponseCode":"0","ResultCode":"0","ResultDesc":"The service request is processed successfully."}`, QueryResult{true, 0, "The service request is processed successfully."}},
		{"cancelled", 200, `{"ResponseCode":"0","ResultCode":"1032","ResultDesc":"Request cancelled by user"}`, QueryResult{true, 1032, "Request cancelled by user"}},
		{"timed out", 200, `{"ResponseCode":"0","ResultCode":"1037","ResultDesc":"DS timeout."}`, QueryResult{true, 1037, "DS timeout."}},
		{"still processing", 500, `{"requestId":"r","errorCode":"500.001.1001","errorMessage":"The transaction is being processed"}`, QueryResult{}},
	}
	for _, tc := range cases {
		d.queryBody = func() (int, string) { return tc.status, tc.body }
		got, err := c.STKQuery(context.Background(), "ws_CO_1")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %+v %v want %+v", tc.name, got, err, tc.want)
		}
	}
	d.queryBody = func() (int, string) { return 500, `{"errorCode":"500.003.1001","errorMessage":"boom"}` }
	var ae *APIError
	if _, err := c.STKQuery(context.Background(), "x"); !errors.As(err, &ae) {
		t.Fatalf("other errors must surface: %v", err)
	}
	d.queryBody = func() (int, string) { return 200, `{"ResponseCode":"0","ResultCode":"abc"}` }
	if _, err := c.STKQuery(context.Background(), "x"); err == nil {
		t.Fatal("a result code that is not a number must not be read as success")
	}
}

func TestNewValidatesConfiguration(t *testing.T) {
	ok := Config{Env: "production", ConsumerKey: "k", ConsumerSecret: "s", Passkey: "p", Shortcode: "174379", CallbackURL: "https://x.example/cb"}
	if _, err := New(ok, http.DefaultClient, time.Now); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*Config){
		"env":              func(c *Config) { c.Env = "live" },
		"no key":           func(c *Config) { c.ConsumerKey = "" },
		"no secret":        func(c *Config) { c.ConsumerSecret = " " },
		"no passkey":       func(c *Config) { c.Passkey = "" },
		"shortcode":        func(c *Config) { c.Shortcode = "abc" },
		"http in prod":     func(c *Config) { c.CallbackURL = "http://x.example/cb" },
		"callback no host": func(c *Config) { c.CallbackURL = "https:///cb" },
		"callback junk":    func(c *Config) { c.CallbackURL = "not a url" },
	}
	for name, mutate := range bad {
		c := ok
		mutate(&c)
		if _, err := New(c, http.DefaultClient, time.Now); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	sb := ok
	sb.Env, sb.CallbackURL = "sandbox", "http://localhost:8080/cb"
	if _, err := New(sb, http.DefaultClient, time.Now); err != nil {
		t.Fatalf("http callback must be tolerated in the sandbox: %v", err)
	}
}

func TestRegisterC2BSendsTheUrlsAndReportsRejection(t *testing.T) {
	var got map[string]any
	var path string
	reply := `{"OriginatorCoversationID":"x","ResponseCode":"0","ResponseDescription":"Success"}`
	status := 200
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/v1/generate", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":"3599"}`))
	})
	mux.HandleFunc("/mpesa/c2b/", func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := New(Config{Env: "sandbox", ConsumerKey: "k", ConsumerSecret: "s", Passkey: "p", Shortcode: "174379",
		CallbackURL: "https://api.example.com/cb", C2BConfirmationURL: "https://api.example.com/c2b/sec/confirmation",
		C2BValidationURL: "https://api.example.com/c2b/sec/validation"}, srv.Client(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	c.base = srv.URL
	if err := c.RegisterC2B(context.Background(), "600638"); err != nil {
		t.Fatal(err)
	}
	if path != "/mpesa/c2b/v2/registerurl" || got["ShortCode"] != "600638" || got["ResponseType"] != "Completed" ||
		got["ConfirmationURL"] != "https://api.example.com/c2b/sec/confirmation" || got["ValidationURL"] != "https://api.example.com/c2b/sec/validation" {
		t.Fatalf("%s %v", path, got)
	}
	reply, status = `{"errorCode":"500.003.1001","errorMessage":"URLs already registered"}`, 500
	var ae *APIError
	if err := c.RegisterC2B(context.Background(), "600638"); !errors.As(err, &ae) || ae.Code != "500.003.1001" {
		t.Fatalf("%v", err)
	}
	if err := c.RegisterC2B(context.Background(), "abc"); err == nil {
		t.Fatal("a non-numeric shortcode was sent")
	}
	c.cfg.C2BConfirmationURL = ""
	if err := c.RegisterC2B(context.Background(), "600638"); err == nil {
		t.Fatal("registering without URLs must fail")
	}
}

func TestFromEnvBuildsTheC2BUrlsFromTheSecret(t *testing.T) {
	env := map[string]string{"MPESA_CONSUMER_KEY": "k", "MPESA_CONSUMER_SECRET": "s", "MPESA_PASSKEY": "p", "MPESA_SHORTCODE": "174379",
		"MPESA_CALLBACK_BASE": "https://api.example.com/", "MPESA_CALLBACK_SECRET": "abcdefghijklmnopqrstuvwx"}
	c, secret, err := FromEnv(func(k string) string { return env[k] }, http.DefaultClient, time.Now)
	if err != nil || secret != "abcdefghijklmnopqrstuvwx" {
		t.Fatal(err)
	}
	if c.cfg.C2BConfirmationURL != "https://api.example.com/v1/payments/mpesa/c2b/abcdefghijklmnopqrstuvwx/confirmation" ||
		c.cfg.C2BValidationURL != "https://api.example.com/v1/payments/mpesa/c2b/abcdefghijklmnopqrstuvwx/validation" ||
		c.cfg.CallbackURL != "https://api.example.com/v1/payments/mpesa/callback/abcdefghijklmnopqrstuvwx" {
		t.Fatalf("%+v", c.cfg)
	}
}
