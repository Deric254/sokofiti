// Package acid holds the isolation proofs: real PostgreSQL, real reducers, parallel writers, no mocks.
// Each test builds signed events, applies them concurrently through store.Apply (the materializer's
// only write path), and asserts (1) the final state equals the serial result and (2) every invariant
// in internal/invariants holds. Every test runs in its own schema, so tests cannot see each other.
package acid_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/invariants"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/migrations"
)

type rig struct {
	t    *testing.T
	st   *store.Store
	url  string // connection string including this test's schema
	priv ed25519.PrivateKey
	seq  atomic.Int64

	logMu sync.Mutex
	log   []event.Event // every event handed to apply, in call order: the "event log" for replay tests
}

var schemaN atomic.Int64

func newRig(t *testing.T) *rig {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	return newRigURL(t, base)
}

// newRigURL is newRig against an explicit server (the restore test builds its own cluster).
func newRigURL(t *testing.T, base string) *rig { return newRigWith(t, base, true) }

func newRigWith(t *testing.T, base string, migrate bool) *rig {
	t.Helper()
	schema := fmt.Sprintf("acid_%d_%d", os.Getpid(), schemaN.Add(1))
	admin, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(base)
	q := u.Query()
	q.Set("search_path", schema+",public") // tables here; PostGIS/pgvector/pg_trgm live in public
	u.RawQuery = q.Encode()
	st, err := store.Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		st.Close()
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		admin.Close()
	})
	if migrate {
		if err := st.Migrate(context.Background(), migrations.FS); err != nil {
			t.Fatal(err)
		}
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return &rig{t: t, st: st, url: u.String(), priv: priv}
}

// newRigNoMigrate returns a rig over an empty schema (the test applies the migrations itself).
func newRigNoMigrate(t *testing.T) *rig {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	return newRigWith(t, base, false)
}

func (r *rig) now() time.Time {
	return time.Now().UTC().Add(time.Duration(r.seq.Add(1)) * time.Microsecond).Truncate(time.Microsecond)
}

// ev builds one signed event. The same returned Event applied twice is a redelivery; a new ev() for the
// same business fact is a re-emission (new event id).
func (r *rig) ev(typ, subjType, subjID string, payload any) event.Event {
	return r.evAs(typ, event.NewUUID(), subjType, subjID, payload, r.now())
}

func (r *rig) evAs(typ, actor, subjType, subjID string, payload any, at time.Time) event.Event {
	r.t.Helper()
	_, raw, err := event.Build(r.priv, "dev", typ, event.Actor{ID: actor, Role: "system"}, event.Subject{ID: subjID, Type: subjType}, payload, at)
	if err != nil {
		r.t.Fatal(err)
	}
	e, err := event.Parse(raw, time.Now())
	if err != nil {
		r.t.Fatalf("%s: %v", typ, err)
	}
	return e
}

func (r *rig) apply(e event.Event) (bool, error) {
	r.logMu.Lock()
	r.log = append(r.log, e)
	r.logMu.Unlock()
	return r.st.Apply(context.Background(), e)
}

func (r *rig) must(e event.Event) {
	r.t.Helper()
	if _, err := r.apply(e); err != nil {
		r.t.Fatalf("apply %s: %v", e.Type, err)
	}
}

// parallel runs fn(0..n-1) at the same instant and waits for all of them.
func parallel(n int, fn func(i int)) {
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	ready.Add(n)
	done.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer done.Done()
			ready.Done()
			<-start
			fn(i)
		}(i)
	}
	ready.Wait()
	close(start)
	done.Wait()
}

func (r *rig) seller() string {
	r.t.Helper()
	user, seller := event.NewUUID(), event.NewUUID()
	r.must(r.ev("user.created", "user", user, map[string]any{"phone": fmt.Sprintf("+2547%08d", r.seq.Add(1)%100000000), "display_name": "S"}))
	r.must(r.ev("seller.created", "seller", seller, map[string]any{"user_id": user, "shop_name": "Shop", "lat": -1.2186, "lng": 36.8856}))
	return seller
}

var rcpt atomic.Int64

func receipt() string { return fmt.Sprintf("RKT%08d", rcpt.Add(1)) }

// payment returns the initiated event and its completion for a top-up of cents.
func (r *rig) payment(seller string, cents int64) (initiated, completed event.Event, id string) {
	id = event.NewUUID()
	initiated = r.ev("payment.initiated", "payment", id, map[string]any{
		"payment_id": id, "seller_id": seller, "purpose": "topup", "amount_cents": cents,
		"msisdn": "254708374149", "checkout_request_id": "ws_" + id[:8], "merchant_request_id": "mr-" + id[:8]})
	completed = r.ev("payment.completed", "payment", id, map[string]any{"payment_id": id, "purpose": "topup", "trans_id": receipt()})
	return
}

func (r *rig) fund(seller string, cents int64) {
	r.t.Helper()
	i, c, _ := r.payment(seller, cents)
	r.must(i)
	r.must(c)
}

func (r *rig) lock(seller string, cents int64, ref string) event.Event {
	return r.ev("wallet.lock", "seller", seller, map[string]any{"seller_id": seller, "amount_cents": cents, "ref": ref})
}

func (r *rig) q(query string, args ...any) (n int64) {
	r.t.Helper()
	if err := r.st.DB.QueryRow(query, args...).Scan(&n); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (r *rig) balances(seller string) (avail, locked int64) {
	r.t.Helper()
	if err := r.st.DB.QueryRow(`SELECT wallet_balance_cents, locked_balance_cents FROM sellers WHERE id = $1`, seller).Scan(&avail, &locked); err != nil {
		r.t.Fatal(err)
	}
	return
}

func (r *rig) invariantsHold() {
	r.t.Helper()
	bad, err := invariants.Check(context.Background(), r.st)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, v := range bad {
		r.t.Errorf("invariant broken: %s", v)
	}
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// invariantsFor returns the names of the broken invariants.
func invariantsFor(r *rig) ([]string, error) {
	bad, err := invariants.Check(context.Background(), r.st)
	var names []string
	for _, v := range bad {
		names = append(names, v.Check)
	}
	return names, err
}
