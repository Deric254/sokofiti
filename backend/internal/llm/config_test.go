package llm

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func names(s Setup) string {
	var n []string
	for _, p := range s.Providers {
		n = append(n, p.Name()+":"+string(p.Tier()))
	}
	return strings.Join(n, ",")
}

func TestFromEnvOrdersFreeThenPaidAsConfigured(t *testing.T) {
	s, err := FromEnv(env(map[string]string{
		"LLM_PROVIDERS":          "gemini, groq ,openrouter,deepseek,anthropic",
		"LLM_GEMINI_API_KEY":     "g",
		"LLM_GEMINI_DAILY_LIMIT": "250",
		"LLM_GROQ_API_KEY":       "q",
		"LLM_OPENROUTER_API_KEY": "o",
		"LLM_DEEPSEEK_API_KEY":   "d",
		"LLM_DEEPSEEK_MODEL":     "deepseek-vision-x",
		"LLM_ANTHROPIC_API_KEY":  "a",
	}), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(s); got != "gemini:free,groq:free,openrouter:free,deepseek:paid,anthropic:paid" {
		t.Fatalf("got %s", got)
	}
	if s.Limits["gemini"] != 250 {
		t.Fatalf("limits: %v", s.Limits)
	}
	if _, ok := s.Providers[4].(*Anthropic); !ok {
		t.Fatal("anthropic must use the native adapter")
	}
	if p := s.Providers[3].(*OpenAICompat); p.ModelName != "deepseek-vision-x" || !p.JSONMode {
		t.Fatalf("deepseek: %+v", p)
	}
}

func TestFromEnvDisallowingFreeTiersKeepsOnlyPaid(t *testing.T) {
	e := env(map[string]string{"LLM_PROVIDERS": "gemini,anthropic", "LLM_GEMINI_API_KEY": "g", "LLM_ANTHROPIC_API_KEY": "a"})
	s, err := FromEnv(e, false, nil)
	if err != nil || names(s) != "anthropic:paid" || len(s.Skipped) != 1 || s.Skipped[0] != "gemini" {
		t.Fatalf("%v %s %v", err, names(s), s.Skipped)
	}
	only := env(map[string]string{"LLM_PROVIDERS": "gemini", "LLM_GEMINI_API_KEY": "g"})
	if _, err := FromEnv(only, false, nil); err == nil {
		t.Fatal("a chain made only of disallowed free providers must be an error")
	}
}

func TestFromEnvCustomAndOverrides(t *testing.T) {
	s, err := FromEnv(env(map[string]string{
		"LLM_PROVIDERS": "ollama,my-gateway", "LLM_OLLAMA_MODEL": "qwen2.5vl",
		"LLM_MY_GATEWAY_KIND": "openai", "LLM_MY_GATEWAY_BASE_URL": "https://llm.example.com/v1", "LLM_MY_GATEWAY_MODEL": "m",
		"LLM_MY_GATEWAY_API_KEY": "k", "LLM_MY_GATEWAY_TIER": "free", "LLM_MY_GATEWAY_JSON_MODE": "true",
	}), true, nil)
	if err != nil || names(s) != "ollama:free,my-gateway:free" {
		t.Fatalf("%v %s", err, names(s))
	}
	if p := s.Providers[0].(*OpenAICompat); p.APIKey != "" || p.ModelName != "qwen2.5vl" {
		t.Fatalf("keyless local provider: %+v", p)
	}
}

func TestFromEnvRejectsMisconfiguration(t *testing.T) {
	cases := map[string]map[string]string{
		"no providers":           {},
		"missing key":            {"LLM_PROVIDERS": "groq"},
		"deepseek without model": {"LLM_PROVIDERS": "deepseek", "LLM_DEEPSEEK_API_KEY": "k"},
		"cloudflare no base url": {"LLM_PROVIDERS": "cloudflare", "LLM_CLOUDFLARE_API_KEY": "k"},
		"unknown, no kind":       {"LLM_PROVIDERS": "acme", "LLM_ACME_API_KEY": "k"},
		"duplicate":              {"LLM_PROVIDERS": "groq,groq", "LLM_GROQ_API_KEY": "k"},
		"bad tier":               {"LLM_PROVIDERS": "groq", "LLM_GROQ_API_KEY": "k", "LLM_GROQ_TIER": "premium"},
		"bad limit":              {"LLM_PROVIDERS": "groq", "LLM_GROQ_API_KEY": "k", "LLM_GROQ_DAILY_LIMIT": "-3"},
		"bad json mode":          {"LLM_PROVIDERS": "groq", "LLM_GROQ_API_KEY": "k", "LLM_GROQ_JSON_MODE": "maybe"},
		"key over plain http":    {"LLM_PROVIDERS": "groq", "LLM_GROQ_API_KEY": "k", "LLM_GROQ_BASE_URL": "http://api.groq.example/v1"},
		"garbage url":            {"LLM_PROVIDERS": "groq", "LLM_GROQ_API_KEY": "k", "LLM_GROQ_BASE_URL": "not a url"},
	}
	for name, e := range cases {
		if _, err := FromEnv(env(e), true, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// loopback over http with a key is fine (local gateway)
	ok := map[string]string{"LLM_PROVIDERS": "groq", "LLM_GROQ_API_KEY": "k", "LLM_GROQ_BASE_URL": "http://127.0.0.1:8080/v1"}
	if _, err := FromEnv(env(ok), true, nil); err != nil {
		t.Errorf("loopback http rejected: %v", err)
	}
}
