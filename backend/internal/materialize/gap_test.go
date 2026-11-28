package materialize

import (
	"strings"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

const gAlert = "99999999-9999-4999-8999-999999999999"

func alertEv(overrides string) event.Event {
	base := `"alert_id":"` + gAlert + `","area":"-26:736","category":"Electronics","price_bracket":"any","demand":120,"supply":0,"gap_index":1,"trend":"increasing","recommendation":"Import opportunity: 120 buyers searching or saving Electronics, 0 listings."`
	return subj("gap.alert_triggered", gAlert, "gap_alert", `{`+base+overrides+`}`)
}

func TestAnAlertIsOpenedOrRefreshedButNeverReopened(t *testing.T) {
	stmts, err := Reduce(alertEv(""))
	if err != nil || len(stmts) != 1 {
		t.Fatalf("%v %d", err, len(stmts))
	}
	sql := stmts[0].SQL
	for _, want := range []string{"INSERT INTO gap_alerts", "'open'", "ON CONFLICT (id) DO UPDATE", "gap_alerts.status = 'open'", "gap_alerts.updated_at <= EXCLUDED.updated_at"} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q:\n%s", want, sql)
		}
	}
	res, err := Reduce(subj("gap.alert_resolved", gAlert, "gap_alert", `{"alert_id":"`+gAlert+`"}`))
	if err != nil || len(res) != 1 || !strings.Contains(res[0].SQL, "status = 'resolved'") || !strings.Contains(res[0].SQL, "AND status = 'open'") {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestAlertValidation(t *testing.T) {
	bad := map[string]event.Event{
		"bad area":          alertEv(`,"area":"nope"`),
		"bad bracket":       alertEv(`,"price_bracket":"cheap"`),
		"no category":       alertEv(`,"category":" "`),
		"long category":     alertEv(`,"category":"` + strings.Repeat("x", 61) + `"`),
		"negative demand":   alertEv(`,"demand":-1`),
		"index above one":   alertEv(`,"gap_index":1.5`),
		"bad trend":         alertEv(`,"trend":"sideways"`),
		"no recommendation": alertEv(`,"recommendation":""`),
		"subject mismatch":  subj("gap.alert_triggered", wSeller, "gap_alert", string(alertEv("").Payload)),
		"subject type":      subj("gap.alert_triggered", gAlert, "seller", string(alertEv("").Payload)),
	}
	for name, e := range bad {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for name, e := range map[string]event.Event{
		"resolve subject": subj("gap.alert_resolved", wSeller, "gap_alert", `{"alert_id":"`+gAlert+`"}`),
		"resolve type":    subj("gap.alert_resolved", gAlert, "seller", `{"alert_id":"`+gAlert+`"}`),
		"resolve id":      subj("gap.alert_resolved", gAlert, "gap_alert", `{"alert_id":"x"}`),
	} {
		if _, err := Reduce(e); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
