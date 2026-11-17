package embed

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// FromEnv builds a chain from EMBED_PROVIDERS (comma-separated, in priority order):
//
//	huggingface -> EMBED_HUGGINGFACE_API_KEY [, EMBED_HUGGINGFACE_ENDPOINT]
//	cloudflare  -> EMBED_CLOUDFLARE_ACCOUNT_ID, EMBED_CLOUDFLARE_API_KEY
//
// It returns (nil, nil) when EMBED_PROVIDERS is unset, so semantic search is simply off and search
// falls back to text matching. Misconfiguration is an error, never a silent skip.
func FromEnv(getenv func(string) string, log *slog.Logger, now func() time.Time, client *http.Client) (*Chain, error) {
	var providers []Embedder
	seen := map[string]bool{}
	for _, name := range strings.Split(getenv("EMBED_PROVIDERS"), ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if seen[name] {
			return nil, fmt.Errorf("embedding provider %q listed twice", name)
		}
		seen[name] = true
		get := func(k string) string { return strings.TrimSpace(getenv("EMBED_" + strings.ToUpper(name) + "_" + k)) }
		switch name {
		case "huggingface":
			if get("API_KEY") == "" {
				return nil, fmt.Errorf("embedding provider huggingface needs EMBED_HUGGINGFACE_API_KEY")
			}
			providers = append(providers, &HuggingFace{Endpoint: get("ENDPOINT"), Token: get("API_KEY"), Client: client})
		case "cloudflare":
			if get("ACCOUNT_ID") == "" || get("API_KEY") == "" {
				return nil, fmt.Errorf("embedding provider cloudflare needs EMBED_CLOUDFLARE_ACCOUNT_ID and EMBED_CLOUDFLARE_API_KEY")
			}
			providers = append(providers, &Cloudflare{AccountID: get("ACCOUNT_ID"), Token: get("API_KEY"), BaseURL: get("BASE_URL"), Client: client})
		default:
			return nil, fmt.Errorf("unknown embedding provider %q (supported: huggingface, cloudflare)", name)
		}
	}
	if len(providers) == 0 {
		return nil, nil
	}
	return NewChain(log, now, providers...)
}
