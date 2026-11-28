// Package analytics copies the event log into ClickHouse for the dashboards, with the personal data left out.
//
// Every event becomes one row of envelope fields (id, type, time, actor role, subject type and id) plus a
// small JSON "props" object. Props are built ONLY from an explicit allowlist of scalar fields per event
// type; nothing else in a payload is ever copied. In particular these never reach ClickHouse: phone numbers,
// email addresses, payer names and numbers, search text, listing titles and descriptions, KRA PINs, the
// discount form's profile. A new event type is envelope-only until someone deliberately allowlists fields.
package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

// Row is one event as ClickHouse stores it.
type Row struct {
	EventID     string
	Type        string
	OccurredAt  time.Time
	ActorRole   string
	SubjectType string
	SubjectID   string
	Props       map[string]any
}

// allow lists, per event type, the payload fields that may be copied; a dotted name reads a nested object.
// Only strings up to maxPropString, numbers and booleans are copied.
var allow = map[string][]string{
	"search.executed":     {"result_count", "source", "latency_ms", "parsed.category", "parsed.subcategory", "cell"},
	"sale.recorded":       {"amount_cents"},
	"payment.completed":   {"purpose"},
	"payment.failed":      {"result_code"},
	"discount.unlocked":   {"saved_cents", "listing_id"},
	"wallet.lock":         {"amount_cents"},
	"gap.alert_triggered": {"area", "category", "price_bracket", "demand", "supply", "gap_index", "trend"},
}

const maxPropString = 120

// Project turns an event into a row. It never fails: an event with no allowlist gets empty props.
func Project(e event.Event) Row {
	row := Row{EventID: e.ID, Type: e.Type, OccurredAt: e.Timestamp.UTC(), ActorRole: e.Actor.Role, SubjectType: e.Subject.Type, SubjectID: e.Subject.ID, Props: map[string]any{}}
	paths := allow[e.Type]
	if len(paths) == 0 {
		return row
	}
	var payload map[string]any
	if json.Unmarshal(e.Payload, &payload) != nil {
		return row
	}
	for _, p := range paths {
		if v, ok := scalar(payload, strings.Split(p, ".")); ok {
			row.Props[p] = v
		}
	}
	return row
}

func scalar(m map[string]any, path []string) (any, bool) {
	v, ok := m[path[0]]
	if !ok {
		return nil, false
	}
	if len(path) > 1 {
		sub, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		return scalar(sub, path[1:])
	}
	switch x := v.(type) {
	case string:
		if len([]rune(x)) > maxPropString {
			return nil, false
		}
		return x, true
	case float64, bool:
		return x, true
	}
	return nil, false
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// Client writes rows to ClickHouse over its HTTP interface.
type Client struct {
	URL      string // e.g. http://clickhouse:8123
	User     string
	Password string
	Database string
	HTTP     *http.Client
}

// New checks the configuration; the database name is interpolated into SQL, so it must be a plain identifier.
func New(baseURL, user, password, database string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("analytics: CLICKHOUSE_URL must be an http(s) URL")
	}
	if !identRe.MatchString(database) {
		return nil, errors.New("analytics: CLICKHOUSE_DATABASE must be letters, digits and underscores")
	}
	return &Client{URL: strings.TrimRight(baseURL, "/"), User: user, Password: password, Database: database, HTTP: hc}, nil
}

func (c *Client) post(ctx context.Context, query string, params url.Values, body []byte) error {
	if params == nil {
		params = url.Values{}
	}
	if body != nil {
		params.Set("query", query)
	}
	u := c.URL + "/?" + params.Encode()
	if body == nil {
		body = []byte(query)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if c.User != "" {
		req.Header.Set("X-ClickHouse-User", c.User)
		req.Header.Set("X-ClickHouse-Key", c.Password)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("clickhouse: %w", redact(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("clickhouse: http %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// redact keeps the request URL (and so any credential in it) out of transport errors.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

// EnsureSchema creates the database and the events table if they are missing. Duplicate rows (an event
// delivered twice) collapse in the background because the table is keyed by (type, time, event id).
func (c *Client) EnsureSchema(ctx context.Context) error {
	if err := c.post(ctx, "CREATE DATABASE IF NOT EXISTS "+c.Database, nil, nil); err != nil {
		return err
	}
	return c.post(ctx, `CREATE TABLE IF NOT EXISTS `+c.Database+`.events (
		event_id UUID,
		type LowCardinality(String),
		occurred_at DateTime64(3, 'UTC'),
		actor_role LowCardinality(String),
		subject_type LowCardinality(String),
		subject_id UUID,
		props String,
		ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
	) ENGINE = ReplacingMergeTree(ingested_at)
	PARTITION BY toYYYYMM(occurred_at)
	ORDER BY (type, occurred_at, event_id)`, nil, nil)
}

type jsonRow struct {
	EventID     string `json:"event_id"`
	Type        string `json:"type"`
	OccurredAt  string `json:"occurred_at"`
	ActorRole   string `json:"actor_role"`
	SubjectType string `json:"subject_type"`
	SubjectID   string `json:"subject_id"`
	Props       string `json:"props"`
}

// Insert writes rows and returns only once ClickHouse has stored them (a synchronous async-insert: it
// batches small inserts on the server but answers after the flush), so a consumer may commit afterwards.
func (c *Client) Insert(ctx context.Context, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, r := range rows {
		props, err := json.Marshal(r.Props)
		if err != nil {
			return err
		}
		if err := enc.Encode(jsonRow{r.EventID, r.Type, r.OccurredAt.UTC().Format("2006-01-02 15:04:05.000"), r.ActorRole, r.SubjectType, r.SubjectID, string(props)}); err != nil {
			return err
		}
	}
	return c.post(ctx, "INSERT INTO "+c.Database+".events (event_id, type, occurred_at, actor_role, subject_type, subject_id, props) FORMAT JSONEachRow",
		url.Values{"async_insert": {"1"}, "wait_for_async_insert": {"1"}}, buf.Bytes())
}
