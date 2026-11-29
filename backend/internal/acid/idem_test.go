package acid_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/idem"
)

// A counting "payment" endpoint behind the middleware: every run really spends money once.
func idemServer(t *testing.T, r *rig, status func(n int32) int) (*httptest.Server, *atomic.Int32) {
	var runs atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := runs.Add(1)
		time.Sleep(30 * time.Millisecond) // long enough for concurrent twins to overlap
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status(n))
		_, _ = w.Write([]byte(`{"run":` + string(rune('0'+n%10)) + `}`))
	})
	srv := httptest.NewServer(idem.Wrap(h, r.st, func(q *http.Request) string { return q.Header.Get("Authorization") }))
	t.Cleanup(srv.Close)
	return srv, &runs
}

func post(t *testing.T, url, key, auth, body string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/v1/pay", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	req.Header.Set("Authorization", auth)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func TestIdempotencyKeyReplaysTheStoredResponse(t *testing.T) {
	r := newRig(t)
	srv, runs := idemServer(t, r, func(int32) int { return 201 })
	c1, b1, _ := post(t, srv.URL, "key-0000001", "Bearer a", `{"amount":500}`)
	c2, b2, h2 := post(t, srv.URL, "key-0000001", "Bearer a", `{"amount":500}`)
	if runs.Load() != 1 {
		t.Fatalf("handler ran %d times for one key", runs.Load())
	}
	if c1 != 201 || c2 != 201 || b1 != b2 || h2.Get("Idempotent-Replay") != "true" {
		t.Fatalf("replay differs: %d %q vs %d %q (replay header %q)", c1, b1, c2, b2, h2.Get("Idempotent-Replay"))
	}
	// without a key every request runs, as before
	post(t, srv.URL, "", "Bearer a", `{"amount":500}`)
	post(t, srv.URL, "", "Bearer a", `{"amount":500}`)
	if runs.Load() != 3 {
		t.Fatalf("requests without a key must run every time, runs=%d", runs.Load())
	}
}

// Twenty identical requests at once: the handler runs exactly once; every other caller is told to wait (409)
// or gets the stored result. Nobody runs it a second time.
func TestConcurrentRequestsWithOneKeyRunOnce(t *testing.T) {
	r := newRig(t)
	srv, runs := idemServer(t, r, func(int32) int { return 201 })
	var ok, wait atomic.Int32
	var bodies sync.Map
	parallel(20, func(int) {
		code, body, _ := post(t, srv.URL, "key-concurrent", "Bearer a", `{"amount":500}`)
		switch code {
		case 201:
			ok.Add(1)
			bodies.Store(body, true)
		case 409:
			wait.Add(1)
		default:
			t.Errorf("unexpected status %d %s", code, body)
		}
	})
	if runs.Load() != 1 {
		t.Fatalf("handler ran %d times", runs.Load())
	}
	distinct := 0
	bodies.Range(func(any, any) bool { distinct++; return true })
	if distinct != 1 || ok.Load()+wait.Load() != 20 {
		t.Fatalf("ok=%d wait=%d distinct bodies=%d", ok.Load(), wait.Load(), distinct)
	}
}

func TestSameKeyDifferentRequestIsRefused(t *testing.T) {
	r := newRig(t)
	srv, runs := idemServer(t, r, func(int32) int { return 201 })
	post(t, srv.URL, "key-0000002", "Bearer a", `{"amount":500}`)
	code, _, _ := post(t, srv.URL, "key-0000002", "Bearer a", `{"amount":999}`)
	if code != 422 || runs.Load() != 1 {
		t.Fatalf("status %d, runs %d: a reused key with a different body must be refused, not run", code, runs.Load())
	}
}

func TestIdempotencyKeysAreScopedPerCaller(t *testing.T) {
	r := newRig(t)
	srv, runs := idemServer(t, r, func(int32) int { return 201 })
	post(t, srv.URL, "shared-key-01", "Bearer alice", `{"x":1}`)
	post(t, srv.URL, "shared-key-01", "Bearer bob", `{"x":1}`)
	if runs.Load() != 2 {
		t.Fatalf("bob's request was treated as alice's replay (runs=%d)", runs.Load())
	}
}

// A 5xx is not a result worth remembering: the key is released so the client's retry runs for real.
func TestServerErrorReleasesTheKey(t *testing.T) {
	r := newRig(t)
	srv, runs := idemServer(t, r, func(n int32) int {
		if n == 1 {
			return 503
		}
		return 201
	})
	c1, _, _ := post(t, srv.URL, "key-0000003", "Bearer a", `{}`)
	c2, _, _ := post(t, srv.URL, "key-0000003", "Bearer a", `{}`)
	c3, _, h3 := post(t, srv.URL, "key-0000003", "Bearer a", `{}`)
	if c1 != 503 || c2 != 201 || c3 != 201 || h3.Get("Idempotent-Replay") != "true" || runs.Load() != 2 {
		t.Fatalf("statuses %d %d %d, runs %d", c1, c2, c3, runs.Load())
	}
}

func TestMalformedKeyIsRejected(t *testing.T) {
	r := newRig(t)
	srv, runs := idemServer(t, r, func(int32) int { return 201 })
	for _, k := range []string{"short", strings.Repeat("k", 200), "has space in it"} {
		if code, _, _ := post(t, srv.URL, k, "Bearer a", `{}`); code != 400 {
			t.Errorf("key %q: status %d, want 400", k, code)
		}
	}
	if runs.Load() != 0 {
		t.Fatal("a request with a malformed key ran")
	}
}
