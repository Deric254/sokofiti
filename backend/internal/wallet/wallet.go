// Package wallet runs the money jobs that must not depend on anyone calling: settling payments whose
// callback never arrived, returning lead-fee holds nobody completed, and checking that the books balance.
// Like every job here it only appends events; the materializer applies them.
package wallet

import (
	"context"
	"log/slog"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/mpesa"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

const (
	// ReconcileAfter is how long a payment may stay pending before we ask Safaricom what became of it.
	ReconcileAfter = time.Hour
	// GiveUpAfter is when a payment Safaricom still cannot tell us about is marked failed. A success that
	// turns up later is still honoured: the reducer completes a failed payment.
	GiveUpAfter = 72 * time.Hour
	// LockTimeout is how long a lead-fee hold waits for the deal to complete before it is released.
	LockTimeout = 24 * time.Hour

	batch = 100
)

// State is the part of the store the jobs read.
type State interface {
	PendingPayments(ctx context.Context, since, before time.Time, limit int) ([]store.Payment, error)
	HeldLocksBefore(ctx context.Context, before time.Time, limit int) ([]store.Lock, error)
	WalletViolations(ctx context.Context) ([]store.WalletViolation, error)
}

// Gateway is the part of Daraja reconciliation needs.
type Gateway interface {
	STKQuery(ctx context.Context, checkoutRequestID string) (mpesa.QueryResult, error)
}

type Service struct {
	State   State
	Gateway Gateway // nil: payments are not reconciled (M-Pesa not configured)
	Emitter *emit.Emitter
	// Claim returns true if this replica may handle the key now, so replicas never settle the same thing twice.
	Claim func(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Log   *slog.Logger
	Now   func() time.Time
	// QueryGap separates Daraja queries (its guidance: never more than one a second).
	QueryGap time.Duration
	Sleep    func(ctx context.Context, d time.Duration) error // tests replace it
}

func (s *Service) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Service) actor() event.Actor {
	return event.Actor{ID: lifecycle.SystemActorID, Role: "system"}
}

// ReconcilePayments asks Safaricom about every payment that has been pending for over an hour and
// settles it. It reports how many it completed and failed; payments Safaricom says are still being
// processed are left for the next pass.
func (s *Service) ReconcilePayments(ctx context.Context) (completed, failed int, err error) {
	if s.Gateway == nil {
		return 0, 0, nil
	}
	now := s.Now()
	pending, err := s.State.PendingPayments(ctx, time.Time{}, now.Add(-ReconcileAfter), batch)
	if err != nil {
		return 0, 0, err
	}
	checked, first := 0, true
	for _, p := range pending {
		if ok, err := s.Claim(ctx, "reconcile:"+p.ID, 10*time.Minute); err != nil || !ok {
			continue
		}
		if !first {
			if err := s.sleep(ctx, s.QueryGap); err != nil {
				return completed, failed, err
			}
		}
		first = false
		checked++
		subject := event.Subject{ID: p.ID, Type: "payment"}
		expired := !p.CreatedAt.After(now.Add(-GiveUpAfter))
		res, err := s.Gateway.STKQuery(ctx, p.CheckoutRequestID)
		var typ string
		var payload map[string]any
		switch {
		case err == nil && res.Final && res.Code == 0:
			typ, payload = "payment.completed", map[string]any{"payment_id": p.ID, "purpose": p.Purpose, "via": "reconciliation"}
		case err == nil && res.Final:
			typ, payload = "payment.failed", map[string]any{"payment_id": p.ID, "reason": mpesa.FailureReason(res.Code, res.Desc), "result_code": res.Code}
		case expired: // Safaricom cannot say, and it has been days
			typ, payload = "payment.failed", map[string]any{"payment_id": p.ID, "reason": "unresolved after 3 days"}
		default:
			if err != nil && ctx.Err() == nil {
				s.Log.Warn("payment query failed; will retry", "payment", p.ID, "err", err)
			}
			continue
		}
		if _, err := s.Emitter.Emit(ctx, typ, s.actor(), subject, payload); err != nil {
			s.Log.Error("reconcile payment", "payment", p.ID, "err", err)
			continue
		}
		if typ == "payment.completed" {
			completed++
		} else {
			failed++
		}
	}
	s.Log.Info("payment reconciliation", "checked", checked, "completed", completed, "failed", failed, "still_pending", checked-completed-failed)
	return completed, failed, nil
}

// ReleaseExpiredLocks returns every hold older than LockTimeout that nobody captured or released.
func (s *Service) ReleaseExpiredLocks(ctx context.Context) (int, error) {
	locks, err := s.State.HeldLocksBefore(ctx, s.Now().Add(-LockTimeout), batch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, l := range locks {
		if ok, err := s.Claim(ctx, "release:"+l.ID, 10*time.Minute); err != nil || !ok {
			continue
		}
		if _, err := s.Emitter.Emit(ctx, "wallet.release", s.actor(), event.Subject{ID: l.SellerID, Type: "seller"},
			map[string]any{"seller_id": l.SellerID, "lock_id": l.ID, "reason": "timeout"}); err != nil {
			s.Log.Error("release lock", "lock", l.ID, "err", err)
			continue
		}
		done++
	}
	if done > 0 {
		s.Log.Info("lead-fee holds released", "count", done)
	}
	return done, nil
}

// CheckInvariant verifies that every seller's balances equal what their ledger and held locks say, and
// logs an error for each that does not. It returns how many sellers are out of balance.
func (s *Service) CheckInvariant(ctx context.Context) (int, error) {
	bad, err := s.State.WalletViolations(ctx)
	if err != nil {
		return 0, err
	}
	for _, v := range bad {
		s.Log.Error("wallet invariant violated", "seller", v.SellerID, "available", v.Available, "ledger_available", v.LedgerAvailable,
			"locked", v.Locked, "ledger_locked", v.LedgerLocked, "held_locks", v.HeldLocks)
	}
	return len(bad), nil
}

// Run releases expired holds every releaseEvery, and reconciles payments and checks the books every
// hourlyEvery, until ctx ends. Each job logs its own failures; none stops the others.
func (s *Service) Run(ctx context.Context, releaseEvery, hourlyEvery time.Duration) {
	rel, hour := time.NewTicker(releaseEvery), time.NewTicker(hourlyEvery)
	defer rel.Stop()
	defer hour.Stop()
	releaseJob := func() {
		if _, err := s.ReleaseExpiredLocks(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("release scan failed", "err", err)
		}
	}
	hourlyJobs := func() {
		if _, _, err := s.ReconcilePayments(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("payment reconciliation failed", "err", err)
		}
		if _, err := s.CheckInvariant(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("wallet invariant check failed", "err", err)
		}
	}
	releaseJob()
	hourlyJobs()
	for {
		select {
		case <-ctx.Done():
			return
		case <-rel.C:
			releaseJob()
		case <-hour.C:
			hourlyJobs()
		}
	}
}
