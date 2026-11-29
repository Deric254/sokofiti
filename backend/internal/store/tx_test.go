package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/dericbi/sokofiti/backend/internal/store"
)

func txStore(t *testing.T) *store.Store {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	st, err := store.Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.DB.Exec(`DROP TABLE IF EXISTS tx_probe; CREATE TABLE tx_probe (k TEXT PRIMARY KEY, v INT NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = st.DB.Exec(`DROP TABLE IF EXISTS tx_probe`) })
	return st
}

func probeCount(t *testing.T, st *store.Store, where string) int {
	t.Helper()
	var n int
	if err := st.DB.QueryRow(`SELECT count(*) FROM tx_probe WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An injected 40001 or 40P01 is retried and the effect lands exactly once.
func TestWithTxRetriesInjectedSerializationFailureAndDeadlock(t *testing.T) {
	for _, code := range []pq.ErrorCode{"40001", "40P01"} {
		st := txStore(t)
		var calls int32
		err := st.WithTx(context.Background(), store.Serializable, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tx_probe (k) VALUES ('once')`); err != nil {
				return err
			}
			if atomic.AddInt32(&calls, 1) <= 2 {
				return &pq.Error{Code: code} // the failed attempts must leave no trace
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if calls != 3 {
			t.Fatalf("%s: want 3 attempts, got %d", code, calls)
		}
		if n := probeCount(t, st, `k = 'once'`); n != 1 {
			t.Fatalf("%s: effect must occur exactly once, found %d rows", code, n)
		}
	}
}

func TestWithTxDoesNotRetryOtherErrorsAndRollsBack(t *testing.T) {
	st := txStore(t)
	boom := errors.New("boom")
	var calls int
	err := st.WithTx(context.Background(), store.ReadCommitted, func(ctx context.Context, tx *sql.Tx) error {
		calls++
		_, _ = tx.ExecContext(ctx, `INSERT INTO tx_probe (k) VALUES ('x')`)
		return boom
	})
	if !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	if n := probeCount(t, st, `true`); n != 0 {
		t.Fatalf("rolled-back insert is visible: %d", n)
	}
}

func TestWithTxGivesUpAfterMaxAttempts(t *testing.T) {
	st := txStore(t)
	var calls int
	err := st.WithTx(context.Background(), store.TxOptions{Isolation: sql.LevelSerializable, MaxAttempts: 3}, func(context.Context, *sql.Tx) error {
		calls++
		return &pq.Error{Code: "40001"}
	})
	if err == nil || calls != 3 || !store.IsRetryable(err) {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestWithTxPanicRollsBackAndRepanics(t *testing.T) {
	st := txStore(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic was swallowed")
			}
		}()
		_ = st.WithTx(context.Background(), store.ReadCommitted, func(ctx context.Context, tx *sql.Tx) error {
			_, _ = tx.ExecContext(ctx, `INSERT INTO tx_probe (k) VALUES ('p')`)
			panic("kaboom")
		})
	}()
	if n := probeCount(t, st, `true`); n != 0 {
		t.Fatalf("panic left a committed row: %d", n)
	}
	// the connection went back to the pool clean
	if err := st.WithTx(context.Background(), store.ReadCommitted, func(ctx context.Context, tx *sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestWithTxRequiresExplicitIsolation(t *testing.T) {
	st := txStore(t)
	err := st.WithTx(context.Background(), store.TxOptions{}, func(context.Context, *sql.Tx) error { return nil })
	if err == nil {
		t.Fatal("a zero TxOptions must be rejected: no implicit driver default")
	}
}

func TestWithTxHonoursContextDeadline(t *testing.T) {
	st := txStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := st.WithTx(ctx, store.ReadCommitted, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT pg_sleep(5)`)
		return err
	})
	if err == nil {
		t.Fatal("deadline ignored")
	}
}

// REAL write skew: both transactions read "no row", both insert. Under SERIALIZABLE one must fail with 40001;
// WithTx retries it, the retry sees the other's row and does nothing. Final state equals the serial result.
func TestRealSerializationFailureIsRetriedToTheSerialResult(t *testing.T) {
	st := txStore(t)
	var wg sync.WaitGroup
	barrier := make(chan struct{})
	var arrived int32
	var attempts int32
	for i, key := range []string{"a", "b"} {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			first := true
			err := st.WithTx(context.Background(), store.Serializable, func(ctx context.Context, tx *sql.Tx) error {
				atomic.AddInt32(&attempts, 1)
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM tx_probe`).Scan(&n); err != nil {
					return err
				}
				if first { // force both first attempts to read before either writes
					first = false
					if atomic.AddInt32(&arrived, 1) == 2 {
						close(barrier)
					}
					<-barrier
				}
				if n == 0 {
					_, err := tx.ExecContext(ctx, `INSERT INTO tx_probe (k) VALUES ($1)`, key)
					return err
				}
				return nil
			})
			if err != nil {
				t.Errorf("%s: %v", key, err)
			}
		}(key)
		_ = i
	}
	wg.Wait()
	if n := probeCount(t, st, `true`); n != 1 {
		t.Fatalf("serial result has exactly 1 row, got %d (write skew leaked)", n)
	}
	if atomic.LoadInt32(&attempts) < 3 {
		t.Fatalf("expected at least one real retry, attempts=%d", attempts)
	}
}

// REAL deadlock: opposite lock order. PostgreSQL kills one (40P01); WithTx retries; both effects land once.
func TestRealDeadlockIsRetriedAndBothEffectsLandOnce(t *testing.T) {
	st := txStore(t)
	if _, err := st.DB.Exec(`INSERT INTO tx_probe (k) VALUES ('r1'), ('r2')`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	barrier := make(chan struct{})
	var arrived, deadlocks int32
	run := func(first, second string) {
		defer wg.Done()
		firstTry := true
		err := st.WithTx(context.Background(), store.ReadCommitted, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE tx_probe SET v = v + 1 WHERE k = $1`, first); err != nil {
				return err
			}
			if firstTry {
				firstTry = false
				if atomic.AddInt32(&arrived, 1) == 2 {
					close(barrier)
				}
				<-barrier
				time.Sleep(50 * time.Millisecond)
			}
			_, err := tx.ExecContext(ctx, `UPDATE tx_probe SET v = v + 1 WHERE k = $1`, second)
			var pe *pq.Error
			if errors.As(err, &pe) && pe.Code == "40P01" {
				atomic.AddInt32(&deadlocks, 1)
			}
			return err
		})
		if err != nil {
			t.Errorf("%s/%s: %v", first, second, err)
		}
	}
	wg.Add(2)
	go run("r1", "r2")
	go run("r2", "r1")
	wg.Wait()
	if atomic.LoadInt32(&deadlocks) == 0 {
		t.Fatal("test did not actually deadlock")
	}
	var v1, v2 int
	_ = st.DB.QueryRow(`SELECT (SELECT v FROM tx_probe WHERE k='r1'), (SELECT v FROM tx_probe WHERE k='r2')`).Scan(&v1, &v2)
	if v1 != 2 || v2 != 2 {
		t.Fatalf("each row must be incremented exactly twice (once per tx): r1=%d r2=%d", v1, v2)
	}
}
