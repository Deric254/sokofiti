package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func post(ctx context.Context, c *http.Client, endpoint, token string, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if c == nil {
		c = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("reading embedding response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embedding provider returned %d", resp.StatusCode) // body omitted: it may echo input
	}
	return raw, nil
}

// HuggingFace calls the Hugging Face Inference API feature-extraction pipeline for the BGE model.
// Endpoint is the full URL; the default is the documented router address for this model, which
// Hugging Face has changed before, so it is configurable.
type HuggingFace struct {
	Endpoint string
	Token    string
	Client   *http.Client
}

const hfDefaultEndpoint = "https://router.huggingface.co/hf-inference/models/" + Model + "/pipeline/feature-extraction"

func (h *HuggingFace) Model() string { return Model }

func (h *HuggingFace) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	endpoint := h.Endpoint
	if endpoint == "" {
		endpoint = hfDefaultEndpoint
	}
	raw, err := post(ctx, h.Client, endpoint, h.Token, map[string]any{"inputs": texts})
	if err != nil {
		return nil, err
	}
	var out [][]float32 // one pooled vector per input; token-level output (3 levels) fails to decode and is rejected
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("unexpected Hugging Face response shape: %w", err)
	}
	return out, nil
}

// Cloudflare calls Workers AI, which hosts the same BGE model.
type Cloudflare struct {
	AccountID string
	Token     string
	BaseURL   string // defaults to the Cloudflare API
	Client    *http.Client
}

func (c *Cloudflare) Model() string { return Model }

func (c *Cloudflare) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	base := c.BaseURL
	if base == "" {
		base = "https://api.cloudflare.com/client/v4"
	}
	endpoint := strings.TrimRight(base, "/") + "/accounts/" + url.PathEscape(c.AccountID) + "/ai/run/@cf/baai/bge-small-en-v1.5"
	raw, err := post(ctx, c.Client, endpoint, c.Token, map[string]any{"text": texts})
	if err != nil {
		return nil, err
	}
	var out struct {
		Success bool `json:"success"`
		Result  struct {
			Data [][]float32 `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || !out.Success {
		return nil, fmt.Errorf("unexpected Cloudflare response")
	}
	return out.Result.Data, nil
}
