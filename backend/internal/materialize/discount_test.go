package materialize

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

const unlockListing = "55555555-5555-4555-8555-555555555555"

func unlockEv(payload string) event.Event {
	e := ev("discount.unlocked", payload)
	e.Subject.Type = "user"
	e.Signature = "sig-abc"
	return e
}

func prices() string {
	return `"listing_id":"` + unlockListing + `","base_price_cents":3500000,"display_price_cents":3850000,"saved_cents":350000`
}

const goodProfile = `"profile":{"email":"amina@example.co.ke","age_bracket":"25-34","gender":"female","consumer_needs":["Electronics","Home"]}`

func TestValidEmail(t *testing.T) {
	for _, ok := range []string{"a@b.co", "amina.w+shop@example.co.ke", "x_y@sub.domain.org"} {
		if !ValidEmail(ok) {
			t.Errorf("rejected %q", ok)
		}
	}
	long := strings.Repeat("a", 65) + "@example.com"
	tooLong := strings.Repeat("a", 250) + "@b.co"
	for _, bad := range []string{"", "a", "a@b", "a@b.", "a@.com", "a@b..com", "@b.com", "a b@c.com", "Amina <a@b.com>", "a@b.com, c@d.com",
		"a@b.com;", `"a"@b.com`, "(c)a@b.com", long, tooLong, "a@b.com\n", "a@b.com>"} {
		if ValidEmail(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestFirstUnlockRecordsConsentBeforeAnythingThatDependsOnIt(t *testing.T) {
	stmts, err := Reduce(unlockEv(`{` + prices() + `,` + goodProfile + `,"consent":{"version":"2026-10"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 4 {
		t.Fatalf("want consent log, consent state, profile, unlock; got %d statements", len(stmts))
	}
	if !strings.Contains(stmts[0].SQL, "INSERT INTO consent_log") || !strings.Contains(stmts[1].SQL, "INSERT INTO consents") {
		t.Fatalf("consent must be recorded first:\n%s\n%s", stmts[0].SQL, stmts[1].SQL)
	}
	if got := fmt.Sprint(stmts[0].Args); !strings.Contains(got, "sig-abc") || !strings.Contains(got, "discount_unlock") || !strings.Contains(got, "2026-10") {
		t.Fatalf("consent_log row must carry purpose, policy version and the event signature: %s", got)
	}
	for _, s := range stmts[2:] {
		if !strings.Contains(s.SQL, "c.purpose = 'discount_unlock' AND c.granted") {
			t.Errorf("statement is not guarded by the consent:\n%s", s.SQL)
		}
	}
}

func TestRepeatUnlockWritesNoConsentAndNoProfileButStaysGuarded(t *testing.T) {
	stmts, err := Reduce(unlockEv(`{` + prices() + `}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 1 || !strings.Contains(stmts[0].SQL, "INSERT INTO discount_unlocks") ||
		!strings.Contains(stmts[0].SQL, "c.granted") || !strings.Contains(stmts[0].SQL, "u.deleted_at IS NULL") {
		t.Fatalf("got %d statements: %+v", len(stmts), stmts)
	}
}

func TestDiscountUnlockedRejectsWhatCanNeverBeApplied(t *testing.T) {
	bad := map[string]string{
		"no listing":       `{"base_price_cents":1,"display_price_cents":1,"saved_cents":0}`,
		"listing not uuid": `{"listing_id":"x","base_price_cents":1,"display_price_cents":1,"saved_cents":0}`,
		"zero base":        `{"listing_id":"` + unlockListing + `","base_price_cents":0,"display_price_cents":0,"saved_cents":0}`,
		"display below":    `{"listing_id":"` + unlockListing + `","base_price_cents":10,"display_price_cents":9,"saved_cents":-1}`,
		"saved mismatch":   `{"listing_id":"` + unlockListing + `","base_price_cents":10,"display_price_cents":11,"saved_cents":5}`,
		"bad email":        `{` + prices() + `,"profile":{"email":"nope","age_bracket":"25-34"}}`,
		"bad age":          `{` + prices() + `,"profile":{"email":"a@b.co","age_bracket":"17-24"}}`,
		"no age":           `{` + prices() + `,"profile":{"email":"a@b.co","age_bracket":""}}`,
		"bad gender":       `{` + prices() + `,"profile":{"email":"a@b.co","age_bracket":"25-34","gender":"x"}}`,
		"unknown need":     `{` + prices() + `,"profile":{"email":"a@b.co","age_bracket":"25-34","consumer_needs":["Weapons"]}}`,
		"duplicate need":   `{` + prices() + `,"profile":{"email":"a@b.co","age_bracket":"25-34","consumer_needs":["Home","Home"]}}`,
		"not an object":    `[]`,
	}
	for name, payload := range bad {
		if _, err := Reduce(unlockEv(payload)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if _, ok := err.(*PayloadError); !ok {
			t.Errorf("%s: %T, want a PayloadError (retrying cannot help)", name, err)
		}
	}
	wrongSubject := ev("discount.unlocked", `{`+prices()+`}`) // subject type "x"
	if _, err := Reduce(wrongSubject); err == nil {
		t.Error("a discount unlock must be about a user")
	}
}

func TestNeedsAreOptionalAndLeftAloneWhenNotSent(t *testing.T) {
	stmts, err := Reduce(unlockEv(`{` + prices() + `,"profile":{"email":"a@b.co","age_bracket":"55+"},"consent":{"version":"v"}}`))
	if err != nil {
		t.Fatal(err)
	}
	profile := stmts[2]
	if profile.Args[4] != "" || !strings.Contains(profile.SQL, "COALESCE(NULLIF($5, '')::JSONB, consumer_needs)") {
		t.Fatalf("absent needs must not overwrite existing ones: %v", profile.Args)
	}
	if profile.Args[3] != (*string)(nil) {
		t.Fatalf("absent gender must be stored as NULL: %#v", profile.Args[3])
	}
}

func TestRevokingDiscountConsentErasesWhatTheGateCollectedAndStaysGuarded(t *testing.T) {
	stmts, err := Reduce(ev("consent.revoked", `{"purpose":"discount_unlock"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 4 {
		t.Fatalf("want log, state, profile erasure, unlock deletion; got %d", len(stmts))
	}
	if !strings.Contains(stmts[2].SQL, "email = NULL, age_bracket = NULL, gender = NULL, consumer_needs = '[]'") ||
		!strings.Contains(stmts[3].SQL, "DELETE FROM discount_unlocks") {
		t.Fatalf("erasure statements missing:\n%s\n%s", stmts[2].SQL, stmts[3].SQL)
	}
	for _, s := range stmts[2:] {
		if !strings.Contains(s.SQL, "NOT c.granted") {
			t.Errorf("erasure must apply only while the consent is actually withdrawn (a late revoke must not erase newer data):\n%s", s.SQL)
		}
	}
	// other purposes erase nothing
	for _, p := range []string{"marketing", "analytics"} {
		if st, _ := Reduce(ev("consent.revoked", `{"purpose":"`+p+`"}`)); len(st) != 2 {
			t.Errorf("revoking %s produced %d statements", p, len(st))
		}
	}
}

func TestEveryConsentRecordCarriesTheEventSignature(t *testing.T) {
	e := ev("consent.granted", `{"purpose":"terms","version":"2026-10"}`)
	e.Signature = "sig-xyz"
	stmts, _ := Reduce(e)
	if !strings.Contains(stmts[0].SQL, "signature") || fmt.Sprint(stmts[0].Args) == "" || !strings.Contains(fmt.Sprint(stmts[0].Args), "sig-xyz") {
		t.Fatalf("consent_log row lacks the signature: %s %v", stmts[0].SQL, stmts[0].Args)
	}
}
