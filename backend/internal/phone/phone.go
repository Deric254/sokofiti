// Package phone normalises user-entered numbers to E.164. Kenya is the default region.
package phone

import (
	"errors"
	"regexp"
	"strings"
)

var (
	e164 = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	ke   = regexp.MustCompile(`^\+254[17][0-9]{8}$`)
	junk = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")
)

var ErrInvalid = errors.New("invalid phone number")

// Normalize accepts +254791360805, 254791360805, 0791360805, 791360805, 00254791360805
// and returns +254791360805. Other countries must be given in full international form.
func Normalize(in string) (string, error) {
	s := junk.Replace(strings.TrimSpace(in))
	switch {
	case strings.HasPrefix(s, "+"):
	case strings.HasPrefix(s, "00"):
		s = "+" + s[2:]
	case strings.HasPrefix(s, "254"):
		s = "+" + s
	case strings.HasPrefix(s, "0") && len(s) == 10:
		s = "+254" + s[1:]
	case len(s) == 9 && (s[0] == '7' || s[0] == '1'):
		s = "+254" + s
	default:
		return "", ErrInvalid
	}
	if !e164.MatchString(s) || (strings.HasPrefix(s, "+254") && !ke.MatchString(s)) {
		return "", ErrInvalid
	}
	return s, nil
}
