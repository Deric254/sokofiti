package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// OpenAICompat speaks the OpenAI chat-completions protocol, which most providers implement:
// OpenAI, Google Gemini, Groq, OpenRouter, Mistral, DeepSeek, Cloudflare Workers AI, Together,
// and local Ollama.
type OpenAICompat struct {
	ProviderName string
	ProviderTier Tier
	BaseURL      string // without trailing /chat/completions
	APIKey       string // empty for local servers
	ModelName    string
	JSONMode     bool // send response_format=json_object
	Client       *http.Client
}

func (p *OpenAICompat) Name() string  { return p.ProviderName }
func (p *OpenAICompat) Tier() Tier    { return p.ProviderTier }
func (p *OpenAICompat) Model() string { return p.ModelName }

func (p *OpenAICompat) Complete(ctx context.Context, r Request) (Response, error) {
	content := []map[string]any{{"type": "text", "text": r.User}}
	for _, im := range r.Images {
		content = append(content, map[string]any{"type": "image_url",
			"image_url": map[string]string{"url": "data:" + im.MIME + ";base64," + base64.StdEncoding.EncodeToString(im.Data)}})
	}
	msgs := []map[string]any{}
	if r.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": r.System})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": content})
	body := map[string]any{"model": p.ModelName, "messages": msgs, "temperature": 0, "max_tokens": maxTokens(r)}
	if r.JSON && p.JSONMode {
		body["response_format"] = map[string]string{"type": "json_object"}
	}
	raw, status, hdr, err := doJSON(ctx, p.Client, strings.TrimRight(p.BaseURL, "/")+"/chat/completions", body,
		map[string]string{"Authorization": "Bearer " + p.APIKey}, p.APIKey != "")
	if err != nil {
		return Response{}, err
	}
	if cerr := classify(status, hdr, raw); cerr != nil {
		return Response{}, cerr
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Prompt           int `json:"prompt_tokens"`
			Completion       int `json:"completion_tokens"`
			DeepSeekCacheHit int `json:"prompt_cache_hit_tokens"`
			Details          struct {
				Cached int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return Response{}, &CallError{Kind: KindTransient, Status: status, Msg: "unparseable provider response"}
	}
	text, _ := out.Choices[0].Message.Content.(string)
	if strings.TrimSpace(text) == "" {
		return Response{}, &CallError{Kind: KindBadRequest, Status: status, Msg: "empty completion"}
	}
	hit := out.Usage.DeepSeekCacheHit
	if hit == 0 {
		hit = out.Usage.Details.Cached
	}
	return Response{Text: text, Provider: p.ProviderName, Model: p.ModelName, Tier: p.ProviderTier,
		Usage: Usage{PromptTokens: out.Usage.Prompt, CompletionTokens: out.Usage.Completion, CacheHitTokens: hit}}, nil
}

func maxTokens(r Request) int {
	if r.MaxTokens > 0 {
		return r.MaxTokens
	}
	return 600
}

// doJSON posts a JSON body. Network failures and timeouts are returned as transient CallErrors.
func doJSON(ctx context.Context, c *http.Client, url string, body any, headers map[string]string, withAuth bool) ([]byte, int, http.Header, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if withAuth || k != "Authorization" {
			req.Header.Set(k, v)
		}
	}
	if c == nil {
		c = &http.Client{Timeout: 45 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, nil, ctx.Err()
		}
		return nil, 0, nil, &CallError{Kind: KindTransient, Msg: "network: " + err.Error()}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, 0, nil, &CallError{Kind: KindTransient, Status: resp.StatusCode, Msg: "reading response: " + err.Error()}
	}
	return raw, resp.StatusCode, resp.Header, nil
}

// classify turns a non-2xx response into a CallError (nil for success). The provider's error
// body is truncated and never includes request content, so it is safe to log.
func classify(status int, hdr http.Header, raw []byte) *CallError {
	if status >= 200 && status < 300 {
		return nil
	}
	msg := fmt.Sprintf("http %d", status)
	var e struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != nil {
		s := fmt.Sprint(e.Error)
		if len(s) > 200 {
			s = s[:200]
		}
		msg += ": " + s
	}
	ce := &CallError{Status: status, Msg: msg}
	switch {
	case status == http.StatusTooManyRequests:
		ce.Kind, ce.RetryAfter = KindRateLimit, retryAfter(hdr)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		ce.Kind = KindAuth
	case status >= 500 || status == http.StatusRequestTimeout:
		ce.Kind = KindTransient
	default:
		ce.Kind = KindBadRequest
	}
	return ce
}

func retryAfter(h http.Header) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}

var errNoProviders = errors.New("no llm providers configured")
