package analytics

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/event"
)

func ev(typ, payload string) event.Event {
	return event.Event{ID: "11111111-1111-4111-8111-111111111111", Type: typ,
		Actor:   event.Actor{ID: "22222222-2222-4222-8222-222222222222", Role: "buyer"},
		Subject: event.Subject{ID: "33333333-3333-4333-8333-333333333333", Type: "search"}, Payload: json.RawMessage(payload),
		Timestamp: time.Date(2026, 11, 22, 9, 30, 15, 123_000_000, time.FixedZone("EAT", 3*3600))}
}

func TestProjectCopiesOnlyAllowlistedScalars(t *testing.T) {
	row := Project(ev("search.executed", `{"query":"my secret search","result_count":0,"source":"vector","latency_ms":42,
		"parsed":{"category":"Electronics","subcategory":"TVs","use_case":"for my mother Jane","keywords":["a"],"price_max":30000},"cell":"-1.28,36.82","extra":"x"}`))
	want := map[string]any{"result_count": 0.0, "source": "vector", "latency_ms": 42.0, "parsed.category": "Electronics", "parsed.subcategory": "TVs", "cell": "-1.28,36.82"}
	if len(row.Props) != len(want) {
		t.Fatalf("props %v", row.Props)
	}
	for k, v := range want {
		if row.Props[k] != v {
			t.Errorf("%s = %v, want %v", k, row.Props[k], v)
		}
	}
	if row.Type != "search.executed" || row.ActorRole != "buyer" || row.SubjectType != "search" || row.SubjectID != "33333333-3333-4333-8333-333333333333" ||
		!row.OccurredAt.Equal(time.Date(2026, 11, 22, 6, 30, 15, 123_000_000, time.UTC)) || row.OccurredAt.Location() != time.UTC {
		t.Fatalf("%+v", row)
	}
}

func TestPersonalDataNeverReachesClickHouse(t *testing.T) {
	secrets := []string{"my secret search", "jane@example.com", "+254708374149", "254708***149", "John Doe", "P051234567K", "Samsung TV", "RKTQDM7W6S-note", "for my mother"}
	cases := map[string]string{
		"search.executed":   `{"query":"my secret search","parsed":{"use_case":"for my mother"},"result_count":1,"msisdn":"254708***149"}`,
		"discount.unlocked": `{"listing_id":"44444444-4444-4444-8444-444444444444","saved_cents":350000,"profile":{"email":"jane@example.com","age_bracket":"25-34"},"consent":{"version":"x"}}`,
		"sale.recorded":     `{"amount_cents":10000,"payer_name":"John Doe","msisdn":"254708***149","bill_ref":"RKTQDM7W6S-note","listing_id":"x","title":"Samsung TV"}`,
		"user.created":      `{"phone":"+254708374149","display_name":"John Doe"}`,
		"seller.updated":    `{"kra_pin":"P051234567K","till_number":"600638","shop_name":"Samsung TV"}`,
		"payment.completed": `{"purpose":"topup","trans_id":"RKTQDM7W6S","msisdn":"254708374149"}`,
	}
	for typ, payload := range cases {
		row := Project(ev(typ, payload))
		blob, _ := json.Marshal(row)
		for _, s := range secrets {
			if strings.Contains(string(blob), s) {
				t.Errorf("%s: %q leaked into %s", typ, s, blob)
			}
		}
	}
	if row := Project(ev("user.created", `{"phone":"+254708374149"}`)); len(row.Props) != 0 {
		t.Fatalf("an event with no allowlist is envelope-only: %v", row.Props)
	}
}

func TestPropsAreBoundedScalarsOnly(t *testing.T) {
	row := Project(ev("gap.alert_triggered", `{"area":"`+strings.Repeat("x", 121)+`","category":"Home","demand":{"nested":1},"supply":[1],"gap_index":0.8,"trend":null,"price_bracket":true}`))
	if _, has := row.Props["area"]; has {
		t.Error("an over-long string is dropped")
	}
	for _, k := range []string{"demand", "supply", "trend"} {
		if _, has := row.Props[k]; has {
			t.Errorf("non-scalar %s copied", k)
		}
	}
	if row.Props["category"] != "Home" || row.Props["gap_index"] != 0.8 || row.Props["price_bracket"] != true {
		t.Fatalf("%v", row.Props)
	}
	if len(Project(ev("search.executed", `not json`)).Props) != 0 || len(Project(ev("search.executed", `{"parsed":"x"}`)).Props) != 0 {
		t.Fatal("malformed payloads give empty props, never an error")
	}
}

type ch struct {
	t       *testing.T
	queries []string
	params  []url.Values
	bodies  []string
	headers []http.Header
	status  int
}

func newCH(t *testing.T) (*ch, *Client) {
	f := &ch{t: t, status: 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.params = append(f.params, r.URL.Query())
		f.headers = append(f.headers, r.Header)
		if q := r.URL.Query().Get("query"); q != "" {
			f.queries, f.bodies = append(f.queries, q), append(f.bodies, string(raw))
		} else {
			f.queries, f.bodies = append(f.queries, string(raw)), append(f.bodies, "")
		}
		w.WriteHeader(f.status)
		if f.status != 200 {
			_, _ = w.Write([]byte("Code: 62. DB::Exception: Syntax error"))
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "default", "pw", "sokofiti", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func TestEnsureSchemaCreatesTheDatabaseAndTheDedupingTable(t *testing.T) {
	f, c := newCH(t)
	if err := c.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.queries) != 2 || f.queries[0] != "CREATE DATABASE IF NOT EXISTS sokofiti" {
		t.Fatalf("%q", f.queries)
	}
	ddl := f.queries[1]
	for _, want := range []string{"CREATE TABLE IF NOT EXISTS sokofiti.events", "ReplacingMergeTree(ingested_at)", "ORDER BY (type, occurred_at, event_id)", "props String", "subject_id UUID"} {
		if !strings.Contains(ddl, want) {
			t.Errorf("DDL lacks %q", want)
		}
	}
	if f.headers[0].Get("X-ClickHouse-User") != "default" || f.headers[0].Get("X-ClickHouse-Key") != "pw" {
		t.Fatal("credentials travel in headers, not in the URL")
	}
	for _, p := range f.params {
		if strings.Contains(p.Encode(), "pw") {
			t.Fatal("password in the URL")
		}
	}
}

func TestInsertSendsOneJSONLinePerRowAndWaitsForTheFlush(t *testing.T) {
	f, c := newCH(t)
	rows := []Row{Project(ev("search.executed", `{"result_count":3,"source":"vector"}`)), Project(ev("user.created", `{"phone":"+254708374149"}`))}
	if err := c.Insert(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
	if f.queries[0] != "INSERT INTO sokofiti.events (event_id, type, occurred_at, actor_role, subject_type, subject_id, props) FORMAT JSONEachRow" {
		t.Fatalf("%q", f.queries[0])
	}
	if p := f.params[0]; p.Get("async_insert") != "1" || p.Get("wait_for_async_insert") != "1" {
		t.Fatalf("an insert must not return before it is stored: %v", p)
	}
	lines := strings.Split(strings.TrimSpace(f.bodies[0]), "\n")
	if len(lines) != 2 {
		t.Fatalf("%q", f.bodies[0])
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	if got["event_id"] != "11111111-1111-4111-8111-111111111111" || got["type"] != "search.executed" || got["occurred_at"] != "2026-11-22 06:30:15.123" ||
		got["actor_role"] != "buyer" || got["props"] != `{"result_count":3,"source":"vector"}` {
		t.Fatalf("%v", got)
	}
	if strings.Contains(f.bodies[0], "254708374149") {
		t.Fatal("a phone number reached the insert body")
	}
	if err := c.Insert(context.Background(), nil); err != nil || len(f.queries) != 1 {
		t.Fatal("inserting nothing must send nothing")
	}
}

func TestClickHouseErrorsAreReportedWithoutLeakingTheUrl(t *testing.T) {
	f, c := newCH(t)
	f.status = 500
	err := c.Insert(context.Background(), []Row{Project(ev("x.y", `{}`))})
	if err == nil || !strings.Contains(err.Error(), "http 500") || !strings.Contains(err.Error(), "Syntax error") {
		t.Fatalf("%v", err)
	}
	down, _ := New("http://127.0.0.1:1", "u", "secret-pw", "sokofiti", &http.Client{Timeout: time.Second})
	err = down.EnsureSchema(context.Background())
	if err == nil || strings.Contains(err.Error(), "secret-pw") || strings.Contains(err.Error(), "127.0.0.1:1/?") {
		t.Fatalf("%v", err)
	}
}

func TestNewValidatesTheConfiguration(t *testing.T) {
	for name, tc := range map[string][2]string{
		"not a url": {"nope", "sokofiti"}, "ftp": {"ftp://x", "sokofiti"}, "no host": {"http://", "sokofiti"},
		"db injection": {"http://x", "a; DROP TABLE x"}, "db empty": {"http://x", ""}, "db dot": {"http://x", "a.b"}, "db starts with digit": {"http://x", "1a"},
	} {
		if _, err := New(tc[0], "", "", tc[1], nil); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if c, err := New("http://clickhouse:8123/", "", "", "sokofiti_2", nil); err != nil || c.URL != "http://clickhouse:8123" {
		t.Fatal(err)
	}
}

type recorder struct {
	rows []Row
	err  error
}

func (r *recorder) Insert(_ context.Context, rows []Row) error {
	r.rows = append(r.rows, rows...)
	return r.err
}

func TestHandlerWritesValidEventsAndDeadLettersTheRest(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC) }
	// a real event, signed by the ingest key, is the only valid input; here we check the failure paths
	r := &recorder{}
	h := Handler(r, now)
	err := h(context.Background(), nil, []byte(`not an event`))
	if err == nil || !bus.IsPermanent(err) {
		t.Fatalf("an unparseable message can never be written and must be permanent: %v", err)
	}
	if len(r.rows) != 0 {
		t.Fatal("nothing should be written")
	}
}

func TestHandlerWritesAValidEventWithoutItsPersonalData(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	_ = pub
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	_, raw, err := event.Build(priv, "k1", "discount.unlocked", event.Actor{ID: "22222222-2222-4222-8222-222222222222", Role: "buyer"},
		event.Subject{ID: "33333333-3333-4333-8333-333333333333", Type: "user"},
		map[string]any{"listing_id": "44444444-4444-4444-8444-444444444444", "saved_cents": 350000, "profile": map[string]any{"email": "jane@example.com"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	if err := Handler(r, func() time.Time { return now })(context.Background(), nil, raw); err != nil {
		t.Fatal(err)
	}
	if len(r.rows) != 1 || r.rows[0].Type != "discount.unlocked" || r.rows[0].Props["saved_cents"] != 350000.0 {
		t.Fatalf("%+v", r.rows)
	}
	if blob, _ := json.Marshal(r.rows[0]); strings.Contains(string(blob), "jane@example.com") {
		t.Fatal("the email reached the row")
	}
	// a ClickHouse outage is not permanent: the consumer retries
	r.err = errors.New("clickhouse down")
	if err := Handler(r, func() time.Time { return now })(context.Background(), nil, raw); err == nil || bus.IsPermanent(err) {
		t.Fatalf("a write failure must be retried: %v", err)
	}
}
