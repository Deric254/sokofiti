package search

import (
	"reflect"
	"testing"
)

func TestTokensDropFillerPunctuationAndDuplicates(t *testing.T) {
	got := Tokens("I need a cheap secondary-screen for my salon, CCTV!", Parsed{Keywords: []string{"monitor", "SCREEN"}})
	want := []string{"secondary", "screen", "salon", "cctv", "monitor"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestTokensAreCappedAndCarryNoSQLPatternSyntax(t *testing.T) {
	got := Tokens("one two three four five six seven eight nine ten", Parsed{})
	if len(got) != 8 {
		t.Fatalf("got %d tokens", len(got))
	}
	for _, tok := range Tokens(`x') | ('y & !z:* <-> \ ' ; DROP`, Parsed{}) {
		for _, r := range tok {
			if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') {
				t.Fatalf("token %q carries pattern syntax", tok)
			}
		}
	}
	if got := Tokens("a I !!", Parsed{}); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestTokensKeepNonLatinLetters(t *testing.T) {
	if got := Tokens("kiti cha mbao", Parsed{}); !reflect.DeepEqual(got, []string{"kiti", "cha", "mbao"}) {
		t.Fatalf("got %v", got)
	}
	if got := Tokens("café", Parsed{}); !reflect.DeepEqual(got, []string{"café"}) {
		t.Fatalf("got %v", got)
	}
}

func TestTextScore(t *testing.T) {
	toks := []string{"samsung", "tv", "55"}
	cases := []struct {
		name           string
		title, desc    string
		trigram, wantL float64 // wantL: expected score
	}{
		{"all tokens", "Samsung TV", "55 inch", 0.1, 1.0},
		{"one of three", "Samsung fridge", "", 0.1, 0.5},
		{"none keeps trigram", "Sofa", "", 0.3, 0.3},
		{"trigram can win", "Samsung fridge", "", 0.9, 0.9},
	}
	for _, tc := range cases {
		if got := TextScore(toks, tc.title, tc.desc, tc.trigram); got < tc.wantL-1e-9 || got > tc.wantL+1e-9 {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.wantL)
		}
	}
	if got := TextScore(nil, "x", "y", 1.7); got != 1 {
		t.Fatalf("trigram must be clamped: %v", got)
	}
}
