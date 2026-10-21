package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

// Anthropic speaks the native Messages API (Claude). The system prompt is marked cacheable.
type Anthropic struct {
	ProviderName string
	ProviderTier Tier
	BaseURL      string // defaults to https://api.anthropic.com
	APIKey       string
	ModelName    string
	Client       *http.Client
}

func (p *Anthropic) Name() string  { return p.ProviderName }
func (p *Anthropic) Tier() Tier    { return p.ProviderTier }
func (p *Anthropic) Model() string { return p.ModelName }

func (p *Anthropic) Complete(ctx context.Context, r Request) (Response, error) {
	content := []map[string]any{}
	for _, im := range r.Images {
		content = append(content, map[string]any{"type": "image",
			"source": map[string]string{"type": "base64", "media_type": im.MIME, "data": base64.StdEncoding.EncodeToString(im.Data)}})
	}
	content = append(content, map[string]any{"type": "text", "text": r.User})
	body := map[string]any{"model": p.ModelName, "max_tokens": maxTokens(r), "temperature": 0,
		"messages": []map[string]any{{"role": "user", "content": content}}}
	if r.System != "" {
		body["system"] = []map[string]any{{"type": "text", "text": r.System, "cache_control": map[string]string{"type": "ephemeral"}}}
	}
	base := p.BaseURL
	if base == "" {
		base = "https://api.anthropic.com"
	}
	raw, status, hdr, err := doJSON(ctx, p.Client, strings.TrimRight(base, "/")+"/v1/messages", body,
		map[string]string{"x-api-key": p.APIKey, "anthropic-version": "2023-06-01"}, true)
	if err != nil {
		return Response{}, err
	}
	if cerr := classify(status, hdr, raw); cerr != nil {
		return Response{}, cerr
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			In        int `json:"input_tokens"`
			Out       int `json:"output_tokens"`
			CacheRead int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Response{}, &CallError{Kind: KindTransient, Status: status, Msg: "unparseable provider response"}
	}
	var text strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return Response{}, &CallError{Kind: KindBadRequest, Status: status, Msg: "empty completion"}
	}
	return Response{Text: text.String(), Provider: p.ProviderName, Model: p.ModelName, Tier: p.ProviderTier,
		Usage: Usage{PromptTokens: out.Usage.In, CompletionTokens: out.Usage.Out, CacheHitTokens: out.Usage.CacheRead}}, nil
}
