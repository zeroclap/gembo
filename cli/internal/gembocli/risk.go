package gembocli

// How far a position's legs are from liquidation (issue #352). The API judges
// each leg; this only words it and, for "positions list -sort risk", orders the
// positions by it. A leg that could not be judged is never shown as safe.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
)

// distanceText is a leg's distance to liquidation, or why there is none. "-" is
// a leg that holds nothing.
func distanceText(r *LegRisk) string {
	switch {
	case r == nil:
		return "-"
	case r.DistancePct.Valid:
		return r.DistancePct.Decimal.StringFixed(1) + "%"
	}
	switch r.Unknown {
	case LegRiskNeverRead:
		return "unknown (not read)"
	case LegRiskStale:
		return "unknown (stale)"
	case LegRiskNoLiquidationPrice:
		return "unknown (none stated)"
	case LegRiskNoPrice:
		return "unknown (no price)"
	}
	return "unknown"
}

// riskRank places a position by its risk: first one with a leg that cannot be
// judged, then by its nearest leg, and last one that holds nothing. A leg whose
// venue states no liquidation price leaves the other leg's distance to judge
// the position by; when neither has one it cannot be judged.
func riskRank(p PositionView) (group int, nearest float64) {
	group, nearest = 2, 0
	held, known, unjudged := 0, 0, false
	for _, r := range []*LegRisk{p.LongRisk, p.ShortRisk} {
		if r == nil {
			continue
		}
		held++
		if r.DistancePct.Valid {
			d := r.DistancePct.Decimal.InexactFloat64()
			if known == 0 || d < nearest {
				nearest = d
			}
			known++
		} else if r.Unknown != LegRiskNoLiquidationPrice {
			unjudged = true
		}
	}
	switch {
	case held == 0:
		return 2, 0
	case unjudged || known == 0:
		return 0, nearest
	}
	return 1, nearest
}

// sortByRisk reorders a list of positions, as the API sent it, by riskRank.
// Positions that rank the same keep the order the API gave them.
func sortByRisk(raw json.RawMessage) (json.RawMessage, []PositionView, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, nil, fmt.Errorf("read positions: %w", err)
	}
	type row struct {
		raw json.RawMessage
		p   PositionView
	}
	rows := make([]row, len(items))
	for i, item := range items {
		rows[i].raw = item
		if err := json.Unmarshal(item, &rows[i].p); err != nil {
			return nil, nil, fmt.Errorf("read positions: %w", err)
		}
	}
	slices.SortStableFunc(rows, func(a, b row) int {
		ag, an := riskRank(a.p)
		bg, bn := riskRank(b.p)
		return cmp.Or(cmp.Compare(ag, bg), cmp.Compare(an, bn))
	})
	var sorted bytes.Buffer
	sorted.WriteByte('[')
	ps := make([]PositionView, len(rows))
	for i, r := range rows {
		if i > 0 {
			sorted.WriteByte(',')
		}
		sorted.Write(r.raw)
		ps[i] = r.p
	}
	sorted.WriteByte(']')
	return sorted.Bytes(), ps, nil
}
