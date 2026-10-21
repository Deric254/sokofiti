package phone

import "testing"

func TestNormalize(t *testing.T) {
	ok := map[string]string{
		"+254791360805": "+254791360805", "254791360805": "+254791360805", "0791360805": "+254791360805",
		"791360805": "+254791360805", "00254791360805": "+254791360805", " 0791 360-805 ": "+254791360805",
		"0112345678": "+254112345678", "+14155550123": "+14155550123",
	}
	for in, want := range ok {
		if got, err := Normalize(in); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "abc", "079136080", "07913608055", "+2547913608", "+254291360805", "+0123456789", "0291360805", "+1234567890123456"} {
		if got, err := Normalize(in); err == nil {
			t.Errorf("Normalize(%q) = %q; want error", in, got)
		}
	}
}
