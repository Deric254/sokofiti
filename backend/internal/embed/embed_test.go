package embed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func vec(first float32) []float32 {
	v := make([]float32, Dim)
	v[0] = first
	v[1] = 1
	return v
}

func TestNormalizeProducesUnitVectorsAndRejectsBadInput(t *testing.T) {
	n, err := Normalize(vec(3))
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, x := range n {
		sum += float64(x) * float64(x)
	}
	if math.Abs(sum-1) > 1e-6 {
		t.Fatalf("norm^2 = %v", sum)
	}
	nan := vec(1)
	nan[5] = float32(math.NaN())
	inf := vec(1)
	inf[5] = float32(math.Inf(1))
	for name, v := range map[string][]float32{"short": make([]float32, 3), "zeros": make([]float32, Dim), "nan": nan, "inf": inf} {
		if _, err := Normalize(v); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestVectorLiteral(t *testing.T) {
	if got := VectorLiteral([]float32{0.5, -1, 0.25}); got != "[0.5,-1,0.25]" {
		t.Fatal(got)
	}
}

type fake struct {
	model string
	calls atomic.Int32
	out   func(texts []string) ([][]float32, error)
}

func (f *fake) Model() string { return f.model }
func (f *fake) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.calls.Add(1)
	return f.out(texts)
}

func ok(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = vec(float32(i))
	}
	return out, nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestChainFailsOverAndCoolsDownTheFailedProvider(t *testing.T) {
	now := time.Now()
	bad := &fake{model: Model, out: func([]string) ([][]float32, error) { return nil, errors.New("503") }}
	good := &fake{model: Model, out: ok}
	c, err := NewChain(quiet(), func() time.Time { return now }, bad, good)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		got, err := c.Embed(context.Background(), []string{"a", "b"})
		if err != nil || len(got) != 2 {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if bad.calls.Load() != 1 {
		t.Fatalf("a failed provider must be skipped while cooling down; called %d times", bad.calls.Load())
	}
	now = now.Add(cooldown + time.Second)
	if _, err := c.Embed(context.Background(), []string{"a"}); err != nil || bad.calls.Load() != 2 {
		t.Fatalf("provider not retried after cooldown: %v calls=%d", err, bad.calls.Load())
	}
}

func TestChainTreatsMalformedOutputAsFailure(t *testing.T) {
	wrongCount := &fake{model: Model, out: func([]string) ([][]float32, error) { return [][]float32{vec(1)}, nil }}
	good := &fake{model: Model, out: ok}
	c, _ := NewChain(quiet(), time.Now, wrongCount, good)
	if got, err := c.Embed(context.Background(), []string{"a", "b"}); err != nil || len(got) != 2 {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestChainReportsTotalFailure(t *testing.T) {
	down := &fake{model: Model, out: func([]string) ([][]float32, error) { return nil, errors.New("down") }}
	c, _ := NewChain(quiet(), time.Now, down)
	if _, err := c.Embed(context.Background(), []string{"x"}); err == nil || !strings.Contains(err.Error(), "all embedding providers failed") {
		t.Fatalf("got %v", err)
	}
}

func TestChainDoesNotPenaliseAProviderForOurOwnCancellation(t *testing.T) {
	slow := &fake{model: Model, out: func([]string) ([][]float32, error) { return nil, context.DeadlineExceeded }}
	c, _ := NewChain(quiet(), time.Now, slow)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Embed(ctx, []string{"x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if c.cooling(0) {
		t.Fatal("cancelled request put a healthy provider in cooldown")
	}
}

func TestChainRefusesToMixModelsAndValidatesInput(t *testing.T) {
	if _, err := NewChain(quiet(), time.Now); err == nil {
		t.Fatal("empty chain accepted")
	}
	if _, err := NewChain(quiet(), time.Now, &fake{model: "a"}, &fake{model: "b"}); err == nil {
		t.Fatal("different models accepted")
	}
	c, _ := NewChain(quiet(), time.Now, &fake{model: Model, out: ok})
	if _, err := c.Embed(context.Background(), nil); err == nil {
		t.Fatal("empty batch accepted")
	}
	if _, err := c.Embed(context.Background(), []string{"  "}); err == nil {
		t.Fatal("blank text accepted")
	}
	if _, err := c.Embed(context.Background(), make([]string, maxBatch+1)); err == nil {
		t.Fatal("oversized batch accepted")
	}
}

func TestLongTextIsTruncatedNotRejected(t *testing.T) {
	var seen int
	f := &fake{model: Model, out: func(texts []string) ([][]float32, error) { seen = len([]rune(texts[0])); return ok(texts) }}
	c, _ := NewChain(quiet(), time.Now, f)
	if _, err := c.Embed(context.Background(), []string{strings.Repeat("é", 5000)}); err != nil || seen != maxTextRune {
		t.Fatalf("err=%v len=%d", err, seen)
	}
}

func TestHuggingFaceProvider(t *testing.T) {
	var gotAuth string
	var body struct{ Inputs []string }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode([][]float32{vec(1), vec(2)})
	}))
	defer srv.Close()
	h := &HuggingFace{Endpoint: srv.URL, Token: "tok"}
	out, err := h.Embed(context.Background(), []string{"a", "b"})
	if err != nil || len(out) != 2 || gotAuth != "Bearer tok" || len(body.Inputs) != 2 {
		t.Fatalf("out=%d err=%v auth=%q body=%v", len(out), err, gotAuth, body)
	}
}

func TestHuggingFaceRejectsTokenLevelOutputAndErrors(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`[[[0.1,0.2],[0.3,0.4]]]`)) // 3 levels: per-token vectors, not pooled
	}))
	defer srv.Close()
	h := &HuggingFace{Endpoint: srv.URL, Token: "t"}
	if _, err := h.Embed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("token-level output accepted")
	}
	status = http.StatusTooManyRequests
	if _, err := h.Embed(context.Background(), []string{"a"}); err == nil || strings.Contains(err.Error(), "0.1") {
		t.Fatalf("got %v (error must not echo the body)", err)
	}
}

func TestCloudflareProvider(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(`{"success":true,"result":{"data":[` + mustJSON(vec(1)) + `]}}`))
	}))
	defer srv.Close()
	c := &Cloudflare{AccountID: "acct/../x", Token: "t", BaseURL: srv.URL}
	out, err := c.Embed(context.Background(), []string{"a"})
	if err != nil || len(out) != 1 {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(path, "acct%2F..%2Fx") && !strings.Contains(path, "acct/../x") {
		t.Fatalf("account id not safely embedded: %q", path)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"success":false}`)) }))
	defer srv2.Close()
	if _, err := (&Cloudflare{AccountID: "a", Token: "t", BaseURL: srv2.URL}).Embed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("success:false accepted")
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if c, err := FromEnv(env(nil), quiet(), time.Now, nil); c != nil || err != nil {
		t.Fatalf("unset must mean off, got %v %v", c, err)
	}
	c, err := FromEnv(env(map[string]string{"EMBED_PROVIDERS": "huggingface, cloudflare", "EMBED_HUGGINGFACE_API_KEY": "k",
		"EMBED_CLOUDFLARE_ACCOUNT_ID": "a", "EMBED_CLOUDFLARE_API_KEY": "k"}), quiet(), time.Now, nil)
	if err != nil || c == nil || c.Model() != Model || len(c.providers) != 2 {
		t.Fatalf("got %v %v", c, err)
	}
	for name, m := range map[string]map[string]string{
		"missing key":   {"EMBED_PROVIDERS": "huggingface"},
		"missing cf id": {"EMBED_PROVIDERS": "cloudflare", "EMBED_CLOUDFLARE_API_KEY": "k"},
		"unknown":       {"EMBED_PROVIDERS": "openai"},
		"duplicate":     {"EMBED_PROVIDERS": "huggingface,huggingface", "EMBED_HUGGINGFACE_API_KEY": "k"},
	} {
		if _, err := FromEnv(env(m), quiet(), time.Now, nil); err == nil {
			t.Errorf("%s: misconfiguration accepted", name)
		}
	}
}
