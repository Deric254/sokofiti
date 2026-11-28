package llm

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type preset struct {
	kind     string // "openai" or "anthropic"
	baseURL  string // empty: the operator must supply LLM_<NAME>_BASE_URL
	model    string // empty: the operator must supply LLM_<NAME>_MODEL
	tier     Tier
	jsonMode bool
	keyless  bool
}

// presets are starting points only. Provider model names and free-tier terms change often:
// every field can be overridden with LLM_<NAME>_MODEL / _BASE_URL / _TIER, and defaults should
// be re-checked against each provider's current documentation before relying on them.
var presets = map[string]preset{
	"gemini":     {"openai", "https://generativelanguage.googleapis.com/v1beta/openai", "gemini-2.5-flash", Free, true, false},
	"groq":       {"openai", "https://api.groq.com/openai/v1", "meta-llama/llama-4-scout-17b-16e-instruct", Free, true, false},
	"openrouter": {"openai", "https://openrouter.ai/api/v1", "google/gemma-3-27b-it:free", Free, false, false},
	"mistral":    {"openai", "https://api.mistral.ai/v1", "pixtral-12b-2409", Free, true, false},
	"cloudflare": {"openai", "", "@cf/meta/llama-3.2-11b-vision-instruct", Free, false, false}, // base URL contains your account id
	"ollama":     {"openai", "http://localhost:11434/v1", "llama3.2-vision", Free, false, true},
	"deepseek":   {"openai", "https://api.deepseek.com", "", Paid, true, false}, // pick a vision-capable model explicitly
	"openai":     {"openai", "https://api.openai.com/v1", "gpt-4o-mini", Paid, true, false},
	"together":   {"openai", "https://api.together.xyz/v1", "", Paid, false, false},
	"anthropic":  {"anthropic", "https://api.anthropic.com", "claude-haiku-5-5", Paid, false, false},
}

// Setup is the result of reading provider configuration.
type Setup struct {
	Providers []Provider
	Limits    map[string]int
	Skipped   []string // free providers left out because free tiers are disallowed
}

// FromEnv builds the provider list from LLM_PROVIDERS (comma-separated, in priority order) and
// per-provider LLM_<NAME>_* variables. allowFree=false drops free-tier providers: free tiers
// often let the provider train on your data, so production should normally disable them.
// Misconfiguration is an error, never a silent skip.
func FromEnv(getenv func(string) string, allowFree bool, client *http.Client) (Setup, error) {
	s := Setup{Limits: map[string]int{}}
	seen := map[string]bool{}
	for _, name := range strings.Split(getenv("LLM_PROVIDERS"), ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if seen[name] {
			return Setup{}, fmt.Errorf("llm provider %q listed twice", name)
		}
		seen[name] = true
		up := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		env := func(k string) string { return strings.TrimSpace(getenv("LLM_" + up + "_" + k)) }

		pr, known := presets[name]
		if !known {
			pr = preset{kind: strings.ToLower(env("KIND")), tier: Paid}
			if pr.kind != "openai" && pr.kind != "anthropic" {
				return Setup{}, fmt.Errorf("llm provider %q is not a preset: set LLM_%s_KIND to openai or anthropic", name, up)
			}
		}
		if v := env("BASE_URL"); v != "" {
			pr.baseURL = v
		}
		if v := env("MODEL"); v != "" {
			pr.model = v
		}
		if v := strings.ToLower(env("TIER")); v != "" {
			if v != string(Free) && v != string(Paid) {
				return Setup{}, fmt.Errorf("LLM_%s_TIER must be free or paid", up)
			}
			pr.tier = Tier(v)
		}
		if v := env("JSON_MODE"); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return Setup{}, fmt.Errorf("LLM_%s_JSON_MODE must be true or false", up)
			}
			pr.jsonMode = b
		}
		if pr.baseURL == "" || pr.model == "" {
			return Setup{}, fmt.Errorf("llm provider %q needs LLM_%s_BASE_URL and LLM_%s_MODEL", name, up, up)
		}
		key := env("API_KEY")
		if key == "" && !pr.keyless {
			return Setup{}, fmt.Errorf("llm provider %q needs LLM_%s_API_KEY", name, up)
		}
		if err := checkURL(pr.baseURL, key != ""); err != nil {
			return Setup{}, fmt.Errorf("llm provider %q: %w", name, err)
		}
		if v := env("DAILY_LIMIT"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return Setup{}, fmt.Errorf("LLM_%s_DAILY_LIMIT must be a non-negative integer", up)
			}
			s.Limits[name] = n
		}
		if pr.tier == Free && !allowFree {
			s.Skipped = append(s.Skipped, name)
			continue
		}
		if pr.kind == "anthropic" {
			s.Providers = append(s.Providers, &Anthropic{ProviderName: name, ProviderTier: pr.tier, BaseURL: pr.baseURL, APIKey: key, ModelName: pr.model, Client: client})
		} else {
			s.Providers = append(s.Providers, &OpenAICompat{ProviderName: name, ProviderTier: pr.tier, BaseURL: pr.baseURL, APIKey: key, ModelName: pr.model, JSONMode: pr.jsonMode, Client: client})
		}
	}
	if len(s.Providers) == 0 {
		if len(s.Skipped) == 0 {
			return Setup{}, fmt.Errorf("LLM_PROVIDERS is not set: list providers in priority order, free first, e.g. gemini,groq,anthropic")
		}
		return Setup{}, fmt.Errorf("every configured llm provider is free-tier and free tiers are disabled (LLM_ALLOW_FREE=false; skipped: %v): add a paid provider or set LLM_ALLOW_FREE=true", s.Skipped)
	}
	return s, nil
}

// checkURL refuses to send an API key over plain HTTP to anything but a loopback address.
func checkURL(raw string, hasKey bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("invalid base URL %q", raw)
	}
	h := u.Hostname()
	if u.Scheme == "http" && hasKey && h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return fmt.Errorf("refusing to send an API key over plain http to %s", h)
	}
	return nil
}
