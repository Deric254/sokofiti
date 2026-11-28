package main

import (
	"io"
	"log/slog"
	"testing"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// A fresh `make init` stack has no LLM_* settings; the api must still start, as its comments and the
// README promise ("every dependency is optional ... never fatal").
func TestQueryParserWithoutProvidersIsNotFatal(t *testing.T) {
	t.Setenv("LLM_PROVIDERS", "")
	p, err := queryParser(quiet(), nil, false)
	if err != nil || p != nil {
		t.Fatalf("want nil parser and no error, got %v, %v", p, err)
	}
	t.Setenv("LLM_PROVIDERS", " , ")
	if p, err = queryParser(quiet(), nil, true); err != nil || p != nil {
		t.Fatalf("blank list in production: got %v, %v", p, err)
	}
}

// A mistaken list stays an error: misconfiguration is never silently skipped.
func TestQueryParserRejectsMistakenProviderList(t *testing.T) {
	t.Setenv("LLM_PROVIDERS", "gemini,gemini")
	if _, err := queryParser(quiet(), nil, false); err == nil {
		t.Fatal("duplicate provider accepted")
	}
	t.Setenv("LLM_PROVIDERS", "no-such-provider")
	if _, err := queryParser(quiet(), nil, false); err == nil {
		t.Fatal("unknown provider accepted")
	}
}
