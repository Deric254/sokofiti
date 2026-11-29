package acid_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

func (r *rig) emitter() *emit.Emitter {
	return &emit.Emitter{Outbox: r.st, Key: r.priv, KeyID: "dev", Now: time.Now}
}

var sysActor = event.Actor{ID: "11111111-1111-4111-8111-111111111111", Role: "system"}

// An emitted event is in state (read-your-writes, no polling) and in the outbox, from one commit.
func TestEmitCommitsStateAndOutboxTogether(t *testing.T) {
	r := newRig(t)
	uid := event.NewUUID()
	id, err := r.emitter().Emit(context.Background(), "user.created", sysActor, event.Subject{ID: uid, Type: "user"},
		map[string]any{"phone": "+254700000001", "display_name": "A"})
	if err != nil {
		t.Fatal(err)
	}
	if !r.st.Applied(context.Background(), id) || r.q(`SELECT count(*) FROM users WHERE id = $1`, uid) != 1 {
		t.Fatal("the write is not visible right after Emit returns")
	}
	if r.q(`SELECT count(*) FROM outbox WHERE id = $1 AND sent_at IS NULL`, id) != 1 {
		t.Fatal("the event is not waiting in the outbox")
	}
	r.invariantsHold()
}

// An event the reducer refuses leaves NOTHING behind, not even its outbox row: the outbox insert happens
// before the state statements, so this proves they roll back together.
func TestRejectedEventLeavesNoOutboxRowAndNoState(t *testing.T) {
	r := newRig(t)
	em := r.emitter()
	if _, err := em.Emit(context.Background(), "user.created", sysActor, event.Subject{ID: event.NewUUID(), Type: "user"},
		map[string]any{"phone": "+254700000002", "display_name": "A"}); err != nil {
		t.Fatal(err)
	}
	before := r.q(`SELECT count(*) FROM outbox`)
	_, err := em.Emit(context.Background(), "user.created", sysActor, event.Subject{ID: event.NewUUID(), Type: "user"},
		map[string]any{"phone": "+254700000002", "display_name": "B"}) // same phone
	if !errors.Is(err, emit.ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
	if after := r.q(`SELECT count(*) FROM outbox`); after != before {
		t.Fatalf("a rejected event left %d outbox row(s)", after-before)
	}
	if n := r.q(`SELECT count(*) FROM events_applied`); n != before {
		t.Fatalf("events_applied (%d) and outbox (%d) disagree", n, before)
	}
	r.invariantsHold()
}

// The same fact emitted by 12 racing callers (a Safaricom retry storm) is one event: one state change, one
// outbox row, and every caller gets the same id and no error.
func TestDeterministicEventIdMakesEmitIdempotentUnderRace(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	init, _, id := r.payment(seller, 800*shilling)
	r.must(init)
	trans := receipt()
	var ids sync.Map
	parallel(12, func(int) {
		got, err := r.emitter().Emit(context.Background(), "payment.completed", sysActor, event.Subject{ID: id, Type: "payment"},
			map[string]any{"payment_id": id, "purpose": "topup", "trans_id": trans},
			event.WithID(event.DeterministicID("payment.completed", id, trans)))
		if err != nil {
			t.Errorf("emit: %v", err)
		}
		ids.Store(got, true)
	})
	n := 0
	ids.Range(func(any, any) bool { n++; return true })
	if n != 1 {
		t.Fatalf("%d distinct ids for one fact", n)
	}
	if got := r.q(`SELECT count(*) FROM outbox WHERE id = $1`, event.DeterministicID("payment.completed", id, trans)); got != 1 {
		t.Fatalf("%d outbox rows", got)
	}
	if avail, _ := r.balances(seller); avail != 800*shilling {
		t.Fatalf("credited %d, want 80000 once", avail)
	}
	r.invariantsHold()
}

// ingestStub plays the log + materializer: it counts deliveries and applies each one to the database.
type ingestStub struct {
	r      *rig
	mu     sync.Mutex
	got    []string
	refuse func(id string) int // status to answer with; 0 = accept
	srv    *httptest.Server
}

func newIngest(r *rig) *ingestStub {
	s := &ingestStub{r: r}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		e, err := event.Parse(raw, time.Now())
		if err != nil {
			w.WriteHeader(400)
			return
		}
		if s.refuse != nil {
			if code := s.refuse(e.ID); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		s.mu.Lock()
		s.got = append(s.got, e.ID)
		s.mu.Unlock()
		_, _ = r.st.Apply(context.Background(), e) // the consumer: idempotent on the event id
		w.WriteHeader(http.StatusAccepted)
	}))
	t := r.t
	t.Cleanup(s.srv.Close)
	return s
}

func (s *ingestStub) relay() *emit.Relay {
	return (&emit.Relay{Store: s.r.st, URL: s.srv.URL, Client: s.srv.Client()}).Init()
}

func TestRelayPublishesInOrderAndMarksSent(t *testing.T) {
	r := newRig(t)
	em := r.emitter()
	var want []string
	for i := 0; i < 15; i++ {
		id, err := em.Emit(context.Background(), "user.created", sysActor, event.Subject{ID: event.NewUUID(), Type: "user"},
			map[string]any{"phone": "+2547000001" + string(rune('0'+i/10)) + string(rune('0'+i%10)), "display_name": "U"})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, id)
	}
	in := newIngest(r)
	n, err := in.relay().DrainOnce(context.Background())
	if err != nil || n != 15 {
		t.Fatalf("drained %d, err %v", n, err)
	}
	if strings.Join(in.got, ",") != strings.Join(want, ",") {
		t.Fatalf("published out of order:\n got  %v\n want %v", in.got, want)
	}
	if left := r.q(`SELECT count(*) FROM outbox WHERE sent_at IS NULL`); left != 0 {
		t.Fatalf("%d rows still unsent", left)
	}
	r.invariantsHold()
}

// ingest permanently refusing one event must not block the ones behind it; the refused one is parked and
// reported by the invariant checker.
func TestRelayParksARefusedEventAndKeepsGoing(t *testing.T) {
	r := newRig(t)
	em := r.emitter()
	var ids []string
	for i := 0; i < 3; i++ {
		id, err := em.Emit(context.Background(), "user.created", sysActor, event.Subject{ID: event.NewUUID(), Type: "user"},
			map[string]any{"phone": "+25470000020" + string(rune('0'+i)), "display_name": "U"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	in := newIngest(r)
	in.refuse = func(id string) int {
		if id == ids[1] {
			return http.StatusUnauthorized
		}
		return 0
	}
	if _, err := in.relay().DrainOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(in.got) != 2 || r.q(`SELECT count(*) FROM outbox WHERE dead_at IS NOT NULL`) != 1 {
		t.Fatalf("delivered %v, dead rows %d", in.got, r.q(`SELECT count(*) FROM outbox WHERE dead_at IS NOT NULL`))
	}
	bad, _ := invariantsFor(r)
	found := false
	for _, v := range bad {
		found = found || v == "outbox_has_no_dead_letters"
	}
	if !found {
		t.Fatalf("a parked event must be reported by the invariant checker, saw %v", bad)
	}
}

// A 5xx from ingest is an outage, not a verdict: the row stays pending, order is kept, and the next drain delivers it.
func TestRelayRetriesAfterAnOutageWithoutReordering(t *testing.T) {
	r := newRig(t)
	em := r.emitter()
	var ids []string
	for i := 0; i < 3; i++ {
		id, _ := em.Emit(context.Background(), "user.created", sysActor, event.Subject{ID: event.NewUUID(), Type: "user"},
			map[string]any{"phone": "+25470000030" + string(rune('0'+i)), "display_name": "U"})
		ids = append(ids, id)
	}
	in := newIngest(r)
	var down atomic.Bool
	down.Store(true)
	in.refuse = func(id string) int {
		if down.Load() {
			return 503
		}
		return 0
	}
	if _, err := in.relay().DrainOnce(context.Background()); err == nil {
		t.Fatal("an outage must surface as an error")
	}
	down.Store(false)
	if n, err := in.relay().DrainOnce(context.Background()); err != nil || n != 3 {
		t.Fatalf("after recovery drained %d, err %v", n, err)
	}
	if strings.Join(in.got, ",") != strings.Join(ids, ",") {
		t.Fatalf("order changed across an outage: %v vs %v", in.got, ids)
	}
}

// ---- real kill -9 ----

// TestChildProcess is not a test: it is the body of the process the tests below kill. It does nothing unless
// ACID_CHILD is set.
func TestChildProcess(t *testing.T) {
	mode := os.Getenv("ACID_CHILD")
	if mode == "" {
		t.Skip("helper process")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, os.Getenv("ACID_DB"))
	if err != nil {
		t.Fatal(err)
	}
	stop := func() { os.Stdout.WriteString("READY\n"); time.Sleep(time.Minute) } // parent kills us while we sleep
	switch mode {
	case "materializer": // die between the dedupe insert (and every state change) and COMMIT
		e, err := event.Parse([]byte(os.Getenv("ACID_EVENT")), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		store.SetBeforeCommitHook(stop)
		_, _ = st.Apply(ctx, e)
	case "relay": // die between the log acknowledging a row and the row being marked sent
		rl := (&emit.Relay{Store: st, URL: os.Getenv("ACID_INGEST"), Client: http.DefaultClient, AfterPublish: stop}).Init()
		_, _ = rl.DrainOnce(ctx)
	}
}

func killChild(t *testing.T, env ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestChildProcess$")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan bool, 1)
	go func() {
		buf := make([]byte, 64)
		n, _ := out.Read(buf)
		ready <- bytes.Contains(buf[:n], []byte("READY"))
	}()
	select {
	case ok := <-ready:
		if !ok {
			_ = cmd.Process.Kill()
			t.Fatal("child exited before reaching the crash point")
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("child never reached the crash point")
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
}

// kill -9 the materializer after it wrote the dedupe row and the state, before COMMIT: nothing is half-applied,
// and re-delivery yields exactly the state a clean run produces.
func TestKillNineMaterializerBetweenDedupeAndCommit(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	init, comp, _ := r.payment(seller, 900*shilling)
	r.must(init)

	killChild(t, "ACID_CHILD=materializer", "ACID_DB="+r.url, "ACID_EVENT="+string(mustJSON(t, comp)))

	if r.st.Applied(context.Background(), comp.ID) {
		t.Fatal("the dedupe row survived a kill before commit: the event would be skipped forever")
	}
	if avail, _ := r.balances(seller); avail != 0 {
		t.Fatalf("half-applied state survived the kill: %d", avail)
	}
	r.must(comp) // redelivery after restart
	r.must(comp) // and a duplicate of the redelivery
	if avail, _ := r.balances(seller); avail != 900*shilling {
		t.Fatalf("balance %d after recovery, want 90000", avail)
	}
	r.invariantsHold()
}

// kill -9 the relay after the log acknowledged a row but before it was marked sent: on restart the row is
// published again (at-least-once), and the consumer's dedupe makes the effect happen once.
func TestKillNineRelayBetweenPublishAndMarkSent(t *testing.T) {
	r := newRig(t)
	seller := r.seller()
	init, _, id := r.payment(seller, 600*shilling)
	r.must(init)
	trans := receipt()
	if _, err := r.emitter().Emit(context.Background(), "payment.completed", sysActor, event.Subject{ID: id, Type: "payment"},
		map[string]any{"payment_id": id, "purpose": "topup", "trans_id": trans}); err != nil {
		t.Fatal(err)
	}
	// the emit applied it in-transaction, so the wallet is already credited
	if avail, _ := r.balances(seller); avail != 600*shilling {
		t.Fatalf("not credited at commit: %d", avail)
	}
	in := newIngest(r)
	killChild(t, "ACID_CHILD=relay", "ACID_DB="+r.url, "ACID_INGEST="+in.srv.URL)

	if len(in.got) != 1 {
		t.Fatalf("the child should have published once before dying, got %d", len(in.got))
	}
	if r.q(`SELECT count(*) FROM outbox WHERE sent_at IS NULL AND dead_at IS NULL`) != 1 {
		t.Fatal("the row must still be pending: it was never marked sent")
	}
	if n, err := in.relay().DrainOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("restart drained %d, err %v", n, err)
	}
	if len(in.got) != 2 || in.got[0] != in.got[1] {
		t.Fatalf("expected the same event delivered twice, got %v", in.got)
	}
	if avail, _ := r.balances(seller); avail != 600*shilling {
		t.Fatalf("double delivery changed the balance to %d", avail)
	}
	if r.q(`SELECT count(*) FROM outbox WHERE sent_at IS NULL`) != 0 {
		t.Fatal("row not marked sent after restart")
	}
	r.invariantsHold()
}
