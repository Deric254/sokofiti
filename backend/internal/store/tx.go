package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

// WithTx is the ONLY way this codebase opens a database transaction (tx_lint_test.go enforces it).
//
// It runs fn in a transaction at the isolation level in opts, commits if fn returns nil and rolls back
// otherwise, including when fn panics (the panic is re-raised after the rollback). A transaction that fails with a
// serialization failure (SQLSTATE 40001) or deadlock (40P01) is retried from the start, up to MaxAttempts,
// with jittered exponential backoff; fn must therefore be safe to run again (all its effects live in the tx).
// The context deadline bounds the whole call, retries included.
func (s *Store) WithTx(ctx context.Context, opts TxOptions, fn func(ctx context.Context, tx *sql.Tx) error) error {
	max := opts.MaxAttempts
	if max <= 0 {
		max = DefaultMaxAttempts
	}
	var err error
	for attempt := 1; attempt <= max; attempt++ {
		if err = s.runTx(ctx, opts, fn); err == nil || !IsRetryable(err) || attempt == max {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff(attempt)):
		}
	}
	if err != nil && IsRetryable(err) {
		return fmt.Errorf("transaction gave up after %d attempts: %w", max, err)
	}
	return err
}

// TxOptions selects isolation explicitly; there is no implicit default.
type TxOptions struct {
	Isolation   sql.IsolationLevel // required: LevelSerializable or LevelReadCommitted
	ReadOnly    bool
	MaxAttempts int // 0 = DefaultMaxAttempts
	// LockKey, if set, queues transactions with the same key behind one another BEFORE the transaction takes
	// its snapshot (a session advisory lock on the same connection). Under SERIALIZABLE this turns foreseeable
	// same-row contention (many events for one seller) into an orderly queue instead of a retry storm.
	// Correctness never depends on it: SERIALIZABLE still guards every anomaly, WithTx still retries.
	LockKey string
}

const DefaultMaxAttempts = 5

// Serializable is for money paths: wallet, payments, lead holds, till payments, invoices.
var Serializable = TxOptions{Isolation: sql.LevelSerializable}

// ReadCommitted is for everything else, which must rely on explicit locks or constraints.
var ReadCommitted = TxOptions{Isolation: sql.LevelReadCommitted}

func (s *Store) runTx(ctx context.Context, opts TxOptions, fn func(context.Context, *sql.Tx) error) (err error) {
	if opts.Isolation != sql.LevelSerializable && opts.Isolation != sql.LevelReadCommitted {
		return errors.New("WithTx: isolation must be set explicitly (Serializable or ReadCommitted)")
	}
	var (
		tx *sql.Tx
		db interface {
			BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
		} = s.DB
	)
	if opts.LockKey != "" {
		conn, cerr := s.DB.Conn(ctx)
		if cerr != nil {
			return cerr
		}
		if _, cerr = conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, opts.LockKey); cerr != nil {
			conn.Close()
			return cerr
		}
		defer func() {
			// Unlock on a fresh context: ctx may be the very thing that expired. If this fails the connection is
			// closed instead of returned to the pool, which ends the session and releases the lock.
			if _, uerr := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, opts.LockKey); uerr != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
			conn.Close()
		}()
		db = conn
	}
	tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: opts.Isolation, ReadOnly: opts.ReadOnly})
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(ctx, tx); err != nil {
		return err
	}
	if testHookBeforeCommit != nil {
		testHookBeforeCommit()
	}
	return tx.Commit()
}

// testHookBeforeCommit lets crash tests stop the process between the last statement and COMMIT. Nil in production.
var testHookBeforeCommit func()

// SetBeforeCommitHook installs f to run after a transaction's last statement and before COMMIT. It exists only
// so crash-recovery tests can kill -9 a process at exactly that point; production code never calls it.
func SetBeforeCommitHook(f func()) { testHookBeforeCommit = f }

// IsRetryable reports serialization failures and deadlocks, the two errors a whole-transaction retry fixes.
func IsRetryable(err error) bool {
	var pe *pq.Error
	return errors.As(err, &pe) && (pe.Code == "40001" || pe.Code == "40P01")
}

func backoff(attempt int) time.Duration {
	base := time.Duration(5<<uint(attempt-1)) * time.Millisecond // 5,10,20,40,80ms
	return base/2 + time.Duration(rand.Int63n(int64(base)))
}

// moneyLockKey names what a money event contends on: its seller. wallet.* events are about the seller; most
// others carry seller_id; payment, sale and invoice events find it on their own row (immutable once set, so the
// lookup before locking cannot go stale). Unknown falls back to the subject, which still serialises that entity.
func (s *Store) moneyLockKey(ctx context.Context, e event.Event) string {
	if e.Subject.Type == "seller" {
		return "seller:" + e.Subject.ID
	}
	var p struct {
		SellerID string `json:"seller_id"`
	}
	if json.Unmarshal(e.Payload, &p) == nil && p.SellerID != "" {
		return "seller:" + p.SellerID
	}
	table := map[string]string{"payment": "payments", "sale": "sales", "invoice": "invoices"}[e.Subject.Type]
	if table != "" {
		var seller sql.NullString
		if err := s.DB.QueryRowContext(ctx, `SELECT seller_id::TEXT FROM `+table+` WHERE id = $1`, e.Subject.ID).Scan(&seller); err == nil && seller.Valid {
			return "seller:" + seller.String
		}
	}
	return e.Subject.Type + ":" + e.Subject.ID
}

// isolationFor picks the isolation level for applying an event: money-moving events are serializable.
func isolationFor(eventType string) TxOptions {
	for _, p := range []string{"payment.", "wallet.", "invoice.", "sale.", "discount."} {
		if strings.HasPrefix(eventType, p) {
			return Serializable
		}
	}
	return ReadCommitted
}
