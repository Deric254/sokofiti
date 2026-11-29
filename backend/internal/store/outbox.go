package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
)

// ApplyAndEnqueue is Apply plus an outbox row, in ONE transaction: the state change, its dedupe row and the
// event waiting to be published commit together or not at all. Redelivering the same event id is a no-op
// (the outbox id is unique), which is what makes a retried command exactly-once.
func (s *Store) ApplyAndEnqueue(ctx context.Context, e event.Event, raw []byte) (bool, error) {
	return s.apply(ctx, e, raw)
}

// Applied reports whether the event is already folded into state. After ApplyAndEnqueue it always is, so
// callers get read-your-writes from the commit itself instead of polling for the materializer.
func (s *Store) Applied(ctx context.Context, eventID string) bool {
	var one int
	return s.DB.QueryRowContext(ctx, `SELECT 1 FROM events_applied WHERE event_id = $1`, eventID).Scan(&one) == nil
}

// OutboxRow is one event waiting to be (or already) published.
type OutboxRow struct {
	Seq     int64
	ID      string
	Subject string
	Payload []byte
}

// OutboxPending returns up to n unsent rows, oldest first.
func (s *Store) OutboxPending(ctx context.Context, n int) ([]OutboxRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT seq, id::TEXT, subject_id, payload FROM outbox WHERE sent_at IS NULL AND dead_at IS NULL ORDER BY seq LIMIT $1`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		if err := rows.Scan(&r.Seq, &r.ID, &r.Subject, &r.Payload); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OutboxMarkSent records that the log acknowledged the event.
func (s *Store) OutboxMarkSent(ctx context.Context, seq int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE outbox SET sent_at = now(), attempts = attempts + 1, last_error = '' WHERE seq = $1 AND sent_at IS NULL`, seq)
	return err
}

// OutboxMarkFailed records a failed publish; the row stays pending.
func (s *Store) OutboxMarkFailed(ctx context.Context, seq int64, msg string) error {
	if len(msg) > 300 {
		msg = msg[:300]
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE outbox SET attempts = attempts + 1, last_error = $2 WHERE seq = $1 AND sent_at IS NULL`, seq, msg)
	return err
}

// OutboxMarkDead parks a row ingest permanently refused so it stops blocking the rows behind it.
func (s *Store) OutboxMarkDead(ctx context.Context, seq int64, msg string) error {
	if len(msg) > 300 {
		msg = msg[:300]
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE outbox SET dead_at = now(), attempts = attempts + 1, last_error = $2 WHERE seq = $1 AND sent_at IS NULL`, seq, msg)
	return err
}

// OutboxPrune deletes rows published more than keep ago.
func (s *Store) OutboxPrune(ctx context.Context, keep time.Duration) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM outbox WHERE sent_at IS NOT NULL AND sent_at < now() - make_interval(secs => $1)`, keep.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OutboxLag is how many events are unsent and how old the oldest is.
func (s *Store) OutboxLag(ctx context.Context) (n int64, oldest time.Duration, err error) {
	var secs sql.NullFloat64
	err = s.DB.QueryRowContext(ctx, `SELECT count(*), EXTRACT(EPOCH FROM now() - min(created_at)) FROM outbox WHERE sent_at IS NULL AND dead_at IS NULL`).Scan(&n, &secs)
	return n, time.Duration(secs.Float64 * float64(time.Second)), err
}

// RelayLock takes the cluster-wide relay lock on a dedicated connection, so exactly one relay publishes at a
// time (publishing in seq order is what keeps one subject's events in order). It returns release, or
// ok=false if another relay holds it.
func (s *Store) RelayLock(ctx context.Context) (release func(), ok bool, err error) {
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	if err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtextextended('sokofiti-outbox-relay', 0))`).Scan(&ok); err != nil || !ok {
		conn.Close()
		return nil, false, err
	}
	return func() {
		if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended('sokofiti-outbox-relay', 0))`); err != nil {
			_ = conn.Raw(func(any) error { return errBadConn })
		}
		conn.Close()
	}, true, nil
}

var errBadConn = errors.New("driver: bad connection")

// ---- idempotency keys ----

// IdemState is what ReserveIdempotency found.
type IdemState int

const (
	IdemReserved   IdemState = iota // first time: run the request
	IdemReplay                      // finished before: return the stored response
	IdemInProgress                  // another request with this key is running
	IdemMismatch                    // the key was used for a different request
)

// IdemResponse is a stored response.
type IdemResponse struct {
	Status      int
	ContentType string
	Body        []byte
}

// ReserveIdempotency claims (scope, key) for a request. An in-progress reservation older than stale is
// taken over (its owner crashed). It is one atomic statement per path, so two concurrent first requests
// cannot both be told IdemReserved.
func (s *Store) ReserveIdempotency(ctx context.Context, scope, key, hash string, stale time.Duration) (IdemState, IdemResponse, error) {
	res, err := s.DB.ExecContext(ctx, `INSERT INTO idempotency_keys (scope, key, request_hash) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, scope, key, hash)
	if err != nil {
		return 0, IdemResponse{}, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return IdemReserved, IdemResponse{}, nil
	}
	var (
		h, state, ct string
		status       sql.NullInt64
		body         []byte
		age          float64
	)
	err = s.DB.QueryRowContext(ctx, `SELECT request_hash, state, status, content_type, body, EXTRACT(EPOCH FROM now() - created_at)
		FROM idempotency_keys WHERE scope = $1 AND key = $2`, scope, key).Scan(&h, &state, &status, &ct, &body, &age)
	if errors.Is(err, sql.ErrNoRows) { // released between our two statements: try once more
		return s.ReserveIdempotency(ctx, scope, key, hash, stale)
	}
	if err != nil {
		return 0, IdemResponse{}, err
	}
	switch {
	case h != hash:
		return IdemMismatch, IdemResponse{}, nil
	case state == "done":
		return IdemReplay, IdemResponse{Status: int(status.Int64), ContentType: ct, Body: body}, nil
	case age > stale.Seconds():
		r, err := s.DB.ExecContext(ctx, `UPDATE idempotency_keys SET created_at = now() WHERE scope = $1 AND key = $2 AND state = 'in_progress' AND created_at = (SELECT created_at FROM idempotency_keys WHERE scope = $1 AND key = $2)`, scope, key)
		if err == nil {
			if n, _ := r.RowsAffected(); n == 1 {
				return IdemReserved, IdemResponse{}, nil
			}
		}
		return IdemInProgress, IdemResponse{}, err
	default:
		return IdemInProgress, IdemResponse{}, nil
	}
}

// FinishIdempotency stores the response so a replay returns it.
func (s *Store) FinishIdempotency(ctx context.Context, scope, key string, r IdemResponse) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE idempotency_keys SET state = 'done', status = $3, content_type = $4, body = $5 WHERE scope = $1 AND key = $2`,
		scope, key, r.Status, r.ContentType, r.Body)
	return err
}

// ReleaseIdempotency forgets a reservation whose request failed in a way worth retrying (a 5xx).
func (s *Store) ReleaseIdempotency(ctx context.Context, scope, key string) {
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope = $1 AND key = $2 AND state = 'in_progress'`, scope, key)
}

// IdempotencyPrune deletes finished keys older than keep.
func (s *Store) IdempotencyPrune(ctx context.Context, keep time.Duration) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE created_at < now() - make_interval(secs => $1)`, keep.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

var _ = fmt.Sprintf
