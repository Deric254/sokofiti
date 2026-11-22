package mpesa

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// CallbackPath is where the platform receives STK Push results; the secret is appended as the last segment.
// C2BPath is where it receives customer payments to a till; the secret is followed by /confirmation or /validation.
const (
	CallbackPath = "/v1/payments/mpesa/callback/"
	C2BPath      = "/v1/payments/mpesa/c2b/"
)

var secretRe = regexp.MustCompile(`^[A-Za-z0-9_\-]{24,128}$`)

// FromEnv builds the client from MPESA_* variables. It returns a nil client, and no error, when none of
// them is set: payments are then off. Setting some but not all is an error, so a typo cannot silently
// leave a deployment unable to take money.
//
//	MPESA_ENV              sandbox (default) or production
//	MPESA_CONSUMER_KEY     from the Daraja portal
//	MPESA_CONSUMER_SECRET
//	MPESA_PASSKEY
//	MPESA_SHORTCODE        the paybill/till that receives payments
//	MPESA_CALLBACK_BASE    the API's public base URL, e.g. https://api.sokofiti.co.ke
//	MPESA_CALLBACK_SECRET  24+ characters of [A-Za-z0-9_-]; becomes the last segment of the callback URL
//
// It also returns the callback secret, which the API uses to authenticate incoming callbacks.
func FromEnv(getenv func(string) string, hc *http.Client, now func() time.Time) (*Client, string, error) {
	names := []string{"MPESA_CONSUMER_KEY", "MPESA_CONSUMER_SECRET", "MPESA_PASSKEY", "MPESA_SHORTCODE", "MPESA_CALLBACK_BASE", "MPESA_CALLBACK_SECRET"}
	var set, missing []string
	for _, n := range names {
		if strings.TrimSpace(getenv(n)) != "" {
			set = append(set, n)
		} else {
			missing = append(missing, n)
		}
	}
	if len(set) == 0 {
		return nil, "", nil
	}
	if len(missing) > 0 {
		return nil, "", errors.New("mpesa: also set " + strings.Join(missing, ", "))
	}
	secret := getenv("MPESA_CALLBACK_SECRET")
	if !secretRe.MatchString(secret) {
		return nil, "", errors.New("mpesa: MPESA_CALLBACK_SECRET must be 24-128 characters of letters, digits, _ and -")
	}
	env := getenv("MPESA_ENV")
	if env == "" {
		env = "sandbox"
	}
	base := strings.TrimRight(getenv("MPESA_CALLBACK_BASE"), "/")
	c, err := New(Config{Env: env, ConsumerKey: getenv("MPESA_CONSUMER_KEY"), ConsumerSecret: getenv("MPESA_CONSUMER_SECRET"),
		Passkey: getenv("MPESA_PASSKEY"), Shortcode: getenv("MPESA_SHORTCODE"), CallbackURL: base + CallbackPath + secret,
		C2BConfirmationURL: base + C2BPath + secret + "/confirmation", C2BValidationURL: base + C2BPath + secret + "/validation"}, hc, now)
	if err != nil {
		return nil, "", err
	}
	return c, secret, nil
}

// FailureReason turns a Daraja result code into the short reason stored on a failed payment.
func FailureReason(code int, desc string) string {
	switch code {
	case 1032:
		return "cancelled"
	case 1:
		return "insufficient_funds"
	case 2001:
		return "wrong_pin"
	}
	if r := []rune(desc); len(r) > 120 {
		desc = string(r[:120])
	}
	return "declined (" + strconv.Itoa(code) + "): " + desc
}
