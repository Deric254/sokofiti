package materialize

import (
	"fmt"
	"math"
	"strings"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/gapkey"
)

var gapTrends = map[string]bool{"increasing": true, "stable": true, "decreasing": true}

// gapAlertTriggered opens a supply-demand gap alert, or refreshes its figures while it stays open. A
// resolved alert is never reopened by a late or replayed event: a gap that returns is a new alert.
func gapAlertTriggered(e event.Event) ([]Stmt, error) {
	var p struct {
		AlertID        string  `json:"alert_id"`
		Area           string  `json:"area"`
		Category       string  `json:"category"`
		PriceBracket   string  `json:"price_bracket"`
		Demand         int     `json:"demand"`
		Supply         int     `json:"supply"`
		GapIndex       float64 `json:"gap_index"`
		Trend          string  `json:"trend"`
		Recommendation string  `json:"recommendation"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	switch {
	case !validUUID(p.AlertID) || e.Subject.ID != p.AlertID || e.Subject.Type != "gap_alert":
		return nil, fmt.Errorf("gap.alert_triggered: subject must be the alert")
	case !gapkey.ValidArea(p.Area) || !gapkey.ValidBracket(p.PriceBracket):
		return nil, fmt.Errorf("gap.alert_triggered: invalid area or price bracket")
	case strings.TrimSpace(p.Category) == "" || len(p.Category) > 60:
		return nil, fmt.Errorf("gap.alert_triggered: invalid category")
	case p.Demand < 0 || p.Supply < 0 || math.IsNaN(p.GapIndex) || math.IsInf(p.GapIndex, 0) || p.GapIndex > 1:
		return nil, fmt.Errorf("gap.alert_triggered: invalid figures")
	case !gapTrends[p.Trend]:
		return nil, fmt.Errorf("gap.alert_triggered: invalid trend")
	case p.Recommendation == "" || len(p.Recommendation) > 300:
		return nil, fmt.Errorf("gap.alert_triggered: invalid recommendation")
	}
	return []Stmt{{`INSERT INTO gap_alerts (id, area, category, price_bracket, status, demand, supply, gap_index, trend, recommendation, opened_at, updated_at)
			VALUES ($1, $2, $3, $4, 'open', $5, $6, $7, $8, $9, $10, $10)
			ON CONFLICT (id) DO UPDATE SET demand = EXCLUDED.demand, supply = EXCLUDED.supply, gap_index = EXCLUDED.gap_index,
				trend = EXCLUDED.trend, recommendation = EXCLUDED.recommendation, updated_at = EXCLUDED.updated_at
			WHERE gap_alerts.status = 'open' AND gap_alerts.updated_at <= EXCLUDED.updated_at`,
		[]any{p.AlertID, p.Area, p.Category, p.PriceBracket, p.Demand, p.Supply, p.GapIndex, p.Trend, p.Recommendation, e.Timestamp}}}, nil
}

func gapAlertResolved(e event.Event) ([]Stmt, error) {
	var p struct {
		AlertID string `json:"alert_id"`
	}
	if err := decode(e, &p); err != nil {
		return nil, err
	}
	if !validUUID(p.AlertID) || e.Subject.ID != p.AlertID || e.Subject.Type != "gap_alert" {
		return nil, fmt.Errorf("gap.alert_resolved: subject must be the alert")
	}
	return []Stmt{{`UPDATE gap_alerts SET status = 'resolved', resolved_at = $2, updated_at = GREATEST(updated_at, $2)
		WHERE id = $1 AND status = 'open'`, []any{p.AlertID, e.Timestamp}}}, nil
}
