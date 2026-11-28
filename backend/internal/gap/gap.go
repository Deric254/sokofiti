// Package gap computes the supply-demand gap (spec 4.2): where buyers are looking for something that few or
// no listings offer. Every 15 minutes, for each (area, category, price bracket):
//
//	demand    = searches_7d + right_swipes_7d + intent_requests_7d
//	supply    = live listings
//	gap       = demand - supply
//	gap_index = gap / max(demand, 1)
//
// A cell with gap_index > 0.7 and demand > 50 raises an alert; it is resolved when the gap closes.
//
// What counts as demand, and why it is the honest reading of the spec:
//   - a search counts only if it carries a location (a ~1 km cell, recorded only for buyers who granted
//     analytics consent) and a category the parser recognised; the others cannot be placed on the map;
//   - a swipe counts where the LISTING is, so it needs no buyer location and every buyer's swipe counts;
//   - deal requests (intent_requests) do not exist yet and contribute 0.
//
// "Neighbourhood" is an area of the map grid (see package gapkey) until there is a neighbourhood gazetteer.
package gap

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/gapkey"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

// Config holds the thresholds, all adjustable (spec: "thresholds configurable").
type Config struct {
	AlertIndex      float64       // alert when gap_index is above this (default 0.7)
	AlertDemand     int           // and demand is above this (default 50)
	MinDemandStored int           // snapshots keep only cells with at least this much demand (default 5)
	Window          time.Duration // how far back demand is counted (default 7 days)
	Retention       time.Duration // how long snapshots are kept (default 90 days)
}

func DefaultConfig() Config {
	return Config{AlertIndex: 0.7, AlertDemand: 50, MinDemandStored: 5, Window: 7 * 24 * time.Hour, Retention: 90 * 24 * time.Hour}
}

const (
	interval  = 15 * time.Minute
	refreshAt = time.Hour // an open alert's figures are refreshed at most this often
	// A cell is "increasing" or "decreasing" when its gap index moved by more than this since a snapshot
	// between three hours and two days old.
	trendDelta  = 0.05
	trendNewest = 3 * time.Hour
	trendOldest = 48 * time.Hour
)

type State interface {
	GapSearches(ctx context.Context, since time.Time) ([]store.GapCount, error)
	GapSwipes(ctx context.Context, since time.Time) ([]store.GapCount, error)
	GapSupply(ctx context.Context) ([]store.GapCount, error)
	PreviousGapIndexes(ctx context.Context, oldest, newest time.Time) (map[store.GapKey]float64, error)
	OpenGapAlerts(ctx context.Context) ([]store.OpenGapAlert, error)
	SaveGapSnapshot(ctx context.Context, at time.Time, rows []store.GapRow, keepAfter time.Time) error
}

type Service struct {
	State   State
	Emitter *emit.Emitter
	// Claim returns true if this replica may do the work for the key now, so replicas never compute the same window twice.
	Claim func(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Log   *slog.Logger
	Now   func() time.Time
	Cfg   Config
}

// Result counts what one run did.
type Result struct {
	Rows, Stored, Opened, Refreshed, Resolved int
	Skipped                                   bool // another replica already did this window
}

type cell struct{ searches, swipes, intents, supply int }

// targets are the rows a counted thing contributes to: always the "any price" row of its (area, category),
// and its own price bracket when it has one.
func targets(bracket string) []string {
	if bracket == "" || !gapkey.ValidBracket(bracket) || bracket == gapkey.Any {
		return []string{gapkey.Any}
	}
	return []string{gapkey.Any, bracket}
}

// Compute reads demand and supply and returns every cell that has either, with its gap and trend.
func (s *Service) Compute(ctx context.Context, now time.Time) ([]store.GapRow, error) {
	since := now.Add(-s.Cfg.Window)
	searches, err := s.State.GapSearches(ctx, since)
	if err != nil {
		return nil, err
	}
	swipes, err := s.State.GapSwipes(ctx, since)
	if err != nil {
		return nil, err
	}
	supply, err := s.State.GapSupply(ctx)
	if err != nil {
		return nil, err
	}
	prev, err := s.State.PreviousGapIndexes(ctx, now.Add(-trendOldest), now.Add(-trendNewest))
	if err != nil {
		return nil, err
	}
	cells := map[store.GapKey]*cell{}
	add := func(counts []store.GapCount, set func(*cell, int)) {
		for _, c := range counts {
			if !gapkey.ValidArea(c.Area) || c.Category == "" || c.N <= 0 {
				continue
			}
			for _, b := range targets(c.Bracket) {
				k := store.GapKey{Area: c.Area, Category: c.Category, Bracket: b}
				if cells[k] == nil {
					cells[k] = &cell{}
				}
				set(cells[k], c.N)
			}
		}
	}
	add(searches, func(c *cell, n int) { c.searches += n })
	add(swipes, func(c *cell, n int) { c.swipes += n })
	add(supply, func(c *cell, n int) { c.supply += n })

	rows := make([]store.GapRow, 0, len(cells))
	for k, c := range cells {
		demand := c.searches + c.swipes + c.intents
		idx := float64(demand-c.supply) / float64(max(demand, 1))
		idx = math.Round(idx*10000) / 10000
		rows = append(rows, store.GapRow{Area: k.Area, Category: k.Category, Bracket: k.Bracket, Searches: c.searches, Swipes: c.swipes, Intents: c.intents,
			Supply: c.supply, Demand: demand, GapIndex: idx, Trend: trend(idx, prev, k)})
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Area != b.Area {
			return a.Area < b.Area
		}
		if a.Category != b.Category {
			return a.Category < b.Category
		}
		return a.Bracket < b.Bracket
	})
	return rows, nil
}

func trend(idx float64, prev map[store.GapKey]float64, k store.GapKey) string {
	p, ok := prev[k]
	// indexes carry four decimals; compare at that precision so a move of exactly the margin is not
	// pushed over it by floating-point noise
	switch moved := math.Round((idx-p)*10000) / 10000; {
	case !ok || math.Abs(moved) <= trendDelta:
		return "stable"
	case idx > p:
		return "increasing"
	}
	return "decreasing"
}

// Firing reports whether a cell is over the alert thresholds.
func (c Config) Firing(r store.GapRow) bool {
	return r.GapIndex > c.AlertIndex && r.Demand > c.AlertDemand
}

var bracketLabel = map[string]string{
	gapkey.Any: "", "lt_1k": " under KES 1,000", "1k_5k": " at KES 1,000-5,000", "5k_20k": " at KES 5,000-20,000",
	"20k_100k": " at KES 20,000-100,000", "gte_100k": " at KES 100,000 or more",
}

// Recommendation is the action an alert suggests.
func Recommendation(category, bracket string, demand, supply int) string {
	if supply == 0 {
		return fmt.Sprintf("Import opportunity: %d buyers searching or saving %s%s, 0 listings.", demand, category, bracketLabel[bracket])
	}
	return fmt.Sprintf("High deficit: %d buyers searching or saving %s%s, only %d listings.", demand, category, bracketLabel[bracket], supply)
}

func (s *Service) emit(ctx context.Context, typ, alertID string, payload map[string]any) error {
	payload["alert_id"] = alertID
	_, err := s.Emitter.Emit(ctx, typ, event.Actor{ID: lifecycle.SystemActorID, Role: "system"}, event.Subject{ID: alertID, Type: "gap_alert"}, payload)
	return err
}

// RunOnce computes the gap, records the snapshot, and opens, refreshes and resolves alerts.
func (s *Service) RunOnce(ctx context.Context) (Result, error) {
	now := s.Now().UTC()
	if ok, err := s.Claim(ctx, "gap:"+now.Truncate(interval).Format(time.RFC3339), interval+5*time.Minute); err != nil || !ok {
		return Result{Skipped: true}, err
	}
	rows, err := s.Compute(ctx, now)
	if err != nil {
		return Result{}, err
	}
	res := Result{Rows: len(rows)}
	var keep []store.GapRow
	for _, r := range rows {
		if r.Demand >= s.Cfg.MinDemandStored {
			keep = append(keep, r)
		}
	}
	if err := s.State.SaveGapSnapshot(ctx, now, keep, now.Add(-s.Cfg.Retention)); err != nil {
		return res, err
	}
	res.Stored = len(keep)

	open, err := s.State.OpenGapAlerts(ctx)
	if err != nil {
		return res, err
	}
	openBy := map[store.GapKey]store.OpenGapAlert{}
	for _, a := range open {
		openBy[a.Key] = a
	}
	firing := map[store.GapKey]store.GapRow{}
	for _, r := range rows {
		if s.Cfg.Firing(r) {
			firing[store.GapKey{Area: r.Area, Category: r.Category, Bracket: r.Bracket}] = r
		}
	}
	for k, r := range firing { // iteration order does not matter: each alert is independent
		o, isOpen := openBy[k]
		if isOpen && now.Sub(o.UpdatedAt) < refreshAt {
			continue
		}
		id := o.ID
		if !isOpen {
			id = event.NewUUID()
		}
		if err := s.emit(ctx, "gap.alert_triggered", id, map[string]any{"area": r.Area, "category": r.Category, "price_bracket": r.Bracket, "demand": r.Demand,
			"supply": r.Supply, "gap_index": r.GapIndex, "trend": r.Trend, "recommendation": Recommendation(r.Category, r.Bracket, r.Demand, r.Supply)}); err != nil {
			s.Log.Error("emit gap alert", "area", r.Area, "category", r.Category, "err", err)
			continue
		}
		if isOpen {
			res.Refreshed++
		} else {
			res.Opened++
		}
	}
	for k, o := range openBy {
		if _, still := firing[k]; still {
			continue
		}
		if err := s.emit(ctx, "gap.alert_resolved", o.ID, map[string]any{}); err != nil {
			s.Log.Error("resolve gap alert", "alert", o.ID, "err", err)
			continue
		}
		res.Resolved++
	}
	s.Log.Info("gap computed", "cells", res.Rows, "stored", res.Stored, "opened", res.Opened, "refreshed", res.Refreshed, "resolved", res.Resolved)
	return res, nil
}

// Run computes immediately and then every 15 minutes until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.RunOnce(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("gap computation failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
