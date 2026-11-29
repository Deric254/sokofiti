// Package store persists derived state in PostgreSQL (the only supported database).
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

type Store struct{ DB *sql.DB }

func Open(ctx context.Context, url string) (*Store, error) {
	db, err := sql.Open("postgres", url)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.DB.Close() }

// Migrate applies embedded *.sql files in name order. Every file is idempotent (IF NOT EXISTS),
// so concurrent or repeated runs are safe.
func (s *Store) Migrate(ctx context.Context, files fs.FS) error {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, n := range names {
		b, err := fs.ReadFile(files, n)
		if err != nil {
			return err
		}
		if _, err := s.DB.ExecContext(ctx, string(b)); err != nil {
			if strings.Contains(err.Error(), "geography") && strings.Contains(err.Error(), "does not exist") {
				return fmt.Errorf("migration %s: PostGIS is required (run CREATE EXTENSION postgis; CockroachDB needs nothing): %w", n, err)
			}
			return fmt.Errorf("migration %s: %w", n, err)
		}
	}
	return nil
}

// Apply folds one event into state exactly once. The dedupe row and the state change commit
// atomically, so redelivery after a crash is harmless. It reports whether the event was new.
func (s *Store) Apply(ctx context.Context, e event.Event) (bool, error) {
	return s.apply(ctx, e, nil)
}

// apply is Apply; with raw != nil it also writes the outbox row in the same transaction.
func (s *Store) apply(ctx context.Context, e event.Event, raw []byte) (bool, error) {
	stmts, err := materialize.Reduce(e)
	if err != nil {
		return false, err
	}
	isNew := false
	opts := isolationFor(e.Type)
	if opts.Isolation == sql.LevelSerializable {
		opts.LockKey = s.moneyLockKey(ctx, e)
	}
	err = s.WithTx(ctx, opts, func(ctx context.Context, tx *sql.Tx) error {
		isNew = false
		res, err := tx.ExecContext(ctx,
			`INSERT INTO events_applied (event_id, event_type) VALUES ($1, $2) ON CONFLICT (event_id) DO NOTHING`,
			e.ID, e.Type)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if raw != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (id, subject_id, payload) VALUES ($1, $2, $3) ON CONFLICT (id) DO NOTHING`, e.ID, e.Subject.ID, raw); err != nil {
				return err
			}
		}
		for _, st := range stmts {
			if _, err := tx.ExecContext(ctx, st.SQL, st.Args...); err != nil {
				err = fmt.Errorf("apply %s: %w", e.Type, err)
				if isIntegrityViolation(err) {
					// e.g. two signups racing for one phone: retrying can never succeed, so park it.
					return &materialize.PayloadError{Err: err}
				}
				return err
			}
		}
		isNew = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return isNew, nil
}

// isIntegrityViolation reports PostgreSQL class 23 errors (unique, check, not-null, foreign key).
func isIntegrityViolation(err error) bool {
	var pe *pq.Error
	return errors.As(err, &pe) && strings.HasPrefix(string(pe.Code), "23")
}

// Get returns one row of a state table as JSON. table must be one of users, sellers, listings.
func (s *Store) Get(ctx context.Context, table, id string) (json.RawMessage, error) {
	switch table {
	case "users", "sellers", "listings":
	default:
		return nil, materialize.ErrNotFound
	}
	var out []byte
	err := s.DB.QueryRowContext(ctx, fmt.Sprintf(`SELECT to_jsonb(t) FROM %s t WHERE id = $1`, table), id).Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, materialize.ErrNotFound
	}
	return out, err
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
