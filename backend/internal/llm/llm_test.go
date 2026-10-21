package llm

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var req = Request{System: "SYS", User: "describe", Images: []Image{{MIME: "image/jpeg", Data: []byte{1, 2, 3}}}, JSON: true}

func TestOpenAICompatWireFormat(t *testing.T) {
	var got map[string]any
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_cache_hit_tokens":90}}`))
	}))
	defer srv.Close()
	p := &OpenAICompat{ProviderName: "x", ProviderTier: Free, BaseURL: srv.URL + "/v1/", APIKey: "k", ModelName: "m", JSONMode: true}
	resp, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/chat/completions" || auth != "Bearer k" || got["model"] != "m" || got["temperature"] != float64(0) {
		t.Fatalf("path=%s auth=%s body=%v", path, auth, got)
	}
	msgs := got["messages"].([]any)
	if msgs[0].(map[string]any)["role"] != "system" || msgs[0].(map[string]any)["content"] != "SYS" {
		t.Fatalf("system message: %v", msgs[0])
	}
	parts := msgs[1].(map[string]any)["content"].([]any)
	img := parts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if parts[0].(map[string]any)["text"] != "describe" || img != "data:image/jpeg;base64,AQID" {
		t.Fatalf("user content: %v", parts)
	}
	if got["response_format"].(map[string]any)["type"] != "json_object" {
		t.Fatal("json mode not requested")
	}
	if resp.Text != `{"ok":true}` || resp.Usage.CacheHitTokens != 90 || resp.Usage.PromptTokens != 100 || resp.Tier != Free {
		t.Fatalf("resp: %+v", resp)
	}

	// JSON mode is only sent when the provider supports it; OpenAI-style cached_tokens also parsed; no key => no auth header
	p2 := &OpenAICompat{ProviderName: "local", BaseURL: srv.URL, ModelName: "m"}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("auth header sent to keyless provider")
		}
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":7}}}`))
	}))
	defer srv2.Close()
	p2.BaseURL = srv2.URL
	r2, err := p2.Complete(context.Background(), req)
	if err != nil || got["response_format"] != nil || r2.Usage.CacheHitTokens != 7 {
		t.Fatalf("keyless: %v %+v body=%v", err, r2, got)
	}
}

func TestAnthropicWireFormat(t *testing.T) {
	var got map[string]any
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"{\"a\":1}"}],"usage":{"input_tokens":50,"output_tokens":9,"cache_read_input_tokens":40}}`))
	}))
	defer srv.Close()
	p := &Anthropic{ProviderName: "claude", ProviderTier: Paid, BaseURL: srv.URL, APIKey: "k", ModelName: "claude-haiku-5-5"}
	resp, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Get("x-api-key") != "k" || hdr.Get("anthropic-version") != "2023-06-01" {
		t.Fatalf("headers: %v", hdr)
	}
	sys := got["system"].([]any)[0].(map[string]any)
	if sys["text"] != "SYS" || sys["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("system: %v", sys)
	}
	blocks := got["messages"].([]any)[0].(map[string]any)["content"].([]any)
	src := blocks[0].(map[string]any)["source"].(map[string]any)
	if blocks[0].(map[string]any)["type"] != "image" || src["media_type"] != "image/jpeg" || src["data"] != "AQID" || blocks[1].(map[string]any)["text"] != "describe" {
		t.Fatalf("content: %v", blocks)
	}
	if resp.Text != `{"a":1}` || resp.Usage.CacheHitTokens != 40 || resp.Usage.CompletionTokens != 9 || resp.Tier != Paid {
		t.Fatalf("resp: %+v", resp)
	}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		status int
		hdr    string
		body   string
		want   Kind
		retry  time.Duration
	}{
		{429, "17", `{"error":"slow down"}`, KindRateLimit, 17 * time.Second},
		{429, "", `{}`, KindRateLimit, 0},
		{401, "", `{"error":{"message":"bad key"}}`, KindAuth, 0},
		{403, "", `{}`, KindAuth, 0},
		{500, "", `oops`, KindTransient, 0},
		{503, "", ``, KindTransient, 0},
		{400, "", `{"error":"image too large"}`, KindBadRequest, 0},
		{404, "", `{"error":"model not found"}`, KindBadRequest, 0},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.hdr != "" {
				w.Header().Set("Retry-After", c.hdr)
			}
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		_, err := (&OpenAICompat{BaseURL: srv.URL, ModelName: "m"}).Complete(context.Background(), req)
		srv.Close()
		ce, ok := err.(*CallError)
		if !ok || ce.Kind != c.want || ce.RetryAfter != c.retry {
			t.Errorf("status %d: got %v", c.status, err)
		}
	}
	// connection refused is transient, not fatal
	_, err := (&OpenAICompat{BaseURL: "http://127.0.0.1:1", ModelName: "m"}).Complete(context.Background(), req)
	if ce, ok := err.(*CallError); !ok || ce.Kind != KindTransient {
		t.Errorf("network error: %v", err)
	}
	// 200 with an empty completion is unusable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"  "}}]}`))
	}))
	defer srv.Close()
	if _, err := (&OpenAICompat{BaseURL: srv.URL}).Complete(context.Background(), req); err == nil {
		t.Error("empty completion accepted")
	}
}

// fake is a scriptable provider.
type fake struct {
	name  string
	tier  Tier
	calls atomic.Int32
	fn    func(n int) (Response, error)
}

func (f *fake) Name() string  { return f.name }
func (f *fake) Tier() Tier    { return f.tier }
func (f *fake) Model() string { return "m-" + f.name }
func (f *fake) Complete(context.Context, Request) (Response, error) {
	n := int(f.calls.Add(1))
	r, err := f.fn(n)
	r.Provider = f.name
	return r, err
}

func ok(text string) func(int) (Response, error) {
	return func(int) (Response, error) { return Response{Text: text}, nil }
}
func fail(k Kind, ra time.Duration) func(int) (Response, error) {
	return func(int) (Response, error) {
		return Response{}, &CallError{Kind: k, Status: 500, RetryAfter: ra, Msg: "boom"}
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newChain(t *testing.T, caps Caps, clk *clock, ps ...Provider) *Chain {
	t.Helper()
	c, err := NewChain(ps, caps, quiet, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestChainPrefersFreeThenFailsOverToPaid(t *testing.T) {
	clk := &clock{time.Now()}
	free := &fake{name: "free", tier: Free, fn: ok("from-free")}
	paid := &fake{name: "paid", tier: Paid, fn: ok("from-paid")}
	c := newChain(t, &MemoryCaps{}, clk, free, paid)
	r, err := c.Complete(context.Background(), req)
	if err != nil || r.Text != "from-free" || paid.calls.Load() != 0 {
		t.Fatalf("free provider must win while healthy: %v %+v paidCalls=%d", err, r, paid.calls.Load())
	}

	free.fn = fail(KindTransient, 0)
	r, err = c.Complete(context.Background(), req)
	if err != nil || r.Text != "from-paid" || len(r.Attempts) != 1 || r.Attempts[0].Provider != "free" {
		t.Fatalf("failover: %v %+v", err, r)
	}
}

func TestChainRateLimitCooldownAndRecovery(t *testing.T) {
	clk := &clock{time.Now()}
	free := &fake{name: "free", tier: Free, fn: fail(KindRateLimit, 2*time.Minute)}
	paid := &fake{name: "paid", tier: Paid, fn: ok("paid")}
	c := newChain(t, &MemoryCaps{}, clk, free, paid)

	c.Complete(context.Background(), req) // free gets 429 -> cooling for 2 min
	for i := 0; i < 3; i++ {
		c.Complete(context.Background(), req)
	}
	if free.calls.Load() != 1 {
		t.Fatalf("rate-limited provider hit %d times during cooldown, want 1", free.calls.Load())
	}
	clk.advance(2*time.Minute + time.Second)
	free.fn = ok("free-again")
	if r, _ := c.Complete(context.Background(), req); r.Text != "free-again" {
		t.Fatalf("provider not retried after cooldown: %+v", r)
	}
}

func TestChainBreakerAndAuthDisable(t *testing.T) {
	clk := &clock{time.Now()}
	flaky := &fake{name: "flaky", tier: Free, fn: fail(KindTransient, 0)}
	badkey := &fake{name: "badkey", tier: Free, fn: fail(KindAuth, 0)}
	paid := &fake{name: "paid", tier: Paid, fn: ok("paid")}
	c := newChain(t, &MemoryCaps{}, clk, flaky, badkey, paid)
	for i := 0; i < 6; i++ {
		c.Complete(context.Background(), req)
	}
	if flaky.calls.Load() != 3 {
		t.Errorf("breaker should open after 3 consecutive failures; flaky called %d times", flaky.calls.Load())
	}
	if badkey.calls.Load() != 1 {
		t.Errorf("provider with rejected credentials called %d times; must be disabled after the first", badkey.calls.Load())
	}
	clk.advance(31 * time.Second)
	c.Complete(context.Background(), req)
	if flaky.calls.Load() != 4 {
		t.Errorf("breaker should half-open after 30s; flaky calls=%d", flaky.calls.Load())
	}
	clk.advance(11 * time.Minute)
	c.Complete(context.Background(), req)
	if badkey.calls.Load() != 2 {
		t.Errorf("auth-disabled provider should be retried after 10 minutes; calls=%d", badkey.calls.Load())
	}
}

func TestChainDailyCapsSpillToNextProviderAndRefundFailures(t *testing.T) {
	clk := &clock{time.Now()}
	caps := &MemoryCaps{Limits: map[string]int{"free": 2, "paid": 1}}
	free := &fake{name: "free", tier: Free, fn: ok("free")}
	paid := &fake{name: "paid", tier: Paid, fn: ok("paid")}
	c := newChain(t, caps, clk, free, paid)
	var texts []string
	for i := 0; i < 3; i++ {
		r, err := c.Complete(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, r.Text)
	}
	if strings.Join(texts, ",") != "free,free,paid" {
		t.Fatalf("order = %v", texts)
	}
	// every cap exhausted: transient (resets tomorrow), and no provider is called
	_, err := c.Complete(context.Background(), req)
	if !IsTransient(err) || free.calls.Load() != 2 || paid.calls.Load() != 1 {
		t.Fatalf("exhausted caps: %v calls free=%d paid=%d", err, free.calls.Load(), paid.calls.Load())
	}

	// a transient failure must not consume quota
	caps2 := &MemoryCaps{Limits: map[string]int{"flaky": 5}}
	flaky := &fake{name: "flaky", tier: Free, fn: fail(KindTransient, 0)}
	c2 := newChain(t, caps2, clk, flaky)
	c2.Complete(context.Background(), req)
	if caps2.Used("flaky") != 0 {
		t.Fatalf("failed call consumed quota: used=%d", caps2.Used("flaky"))
	}
}

func TestChainErrorSemantics(t *testing.T) {
	clk := &clock{time.Now()}
	a := &fake{name: "a", tier: Free, fn: fail(KindBadRequest, 0)}
	b := &fake{name: "b", tier: Paid, fn: fail(KindBadRequest, 0)}
	_, err := newChain(t, &MemoryCaps{}, clk, a, b).Complete(context.Background(), req)
	if err == nil || IsTransient(err) {
		t.Fatalf("every provider rejecting the request is permanent: %v", err)
	}
	if ce := err.(*ChainError); len(ce.Attempts) != 2 {
		t.Fatalf("attempts: %+v", ce.Attempts)
	}
	b.fn = fail(KindTransient, 0)
	if _, err := newChain(t, &MemoryCaps{}, clk, a, b).Complete(context.Background(), req); !IsTransient(err) {
		t.Fatalf("one outage makes the whole failure retryable: %v", err)
	}
	if _, err := NewChain(nil, &MemoryCaps{}, quiet, clk.now); err == nil {
		t.Fatal("empty chain accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newChain(t, &MemoryCaps{}, clk, a).Complete(ctx, req); err != context.Canceled {
		t.Fatalf("cancelled context: %v", err)
	}
}

func TestRedisCapsAreGlobalAndExact(t *testing.T) {
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set")
	}
	opt, _ := redis.ParseURL(url)
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	now := time.Now()
	name := "t" + time.Now().Format("150405.000000")
	caps := &RedisCaps{RDB: rdb, Limits: map[string]int{name: 5}, Now: func() time.Time { return now }}
	var granted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := caps.Reserve(context.Background(), name); err == nil && ok {
				granted.Add(1)
			}
		}()
	}
	wg.Wait()
	if granted.Load() != 5 {
		t.Fatalf("20 concurrent requests against a cap of 5 granted %d", granted.Load())
	}
	caps.Refund(context.Background(), name)
	if ok, _ := caps.Reserve(context.Background(), name); !ok {
		t.Fatal("refund did not free a slot")
	}
	now = now.Add(24 * time.Hour) // next UTC day: fresh quota
	if ok, _ := caps.Reserve(context.Background(), name); !ok {
		t.Fatal("cap did not reset on a new day")
	}
	if ok, _ := (&RedisCaps{RDB: rdb, Now: time.Now}).Reserve(context.Background(), "unlimited"); !ok {
		t.Fatal("provider without a limit must be unlimited")
	}
}
