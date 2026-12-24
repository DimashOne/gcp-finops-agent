package finops

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// BreakdownGroup is the cost of one combination of dimension values.
type BreakdownGroup struct {
	Key          map[string]string `json:"key"` // an empty value means the source states none
	Cost         float64           `json:"cost"`
	Pct          float64           `json:"pct"`
	PreviousCost *float64          `json:"previous_cost,omitempty"`
	Change       *float64          `json:"change,omitempty"`
	ChangePct    *float64          `json:"change_pct,omitempty"` // absent when there was no cost before

	previous float64
}

// BreakdownResult splits the full cost of a period. Groups are complete, so they add up to Total.
type BreakdownResult struct {
	GroupBy       []string         `json:"group_by"`
	Total         float64          `json:"total"`
	PreviousTotal *float64         `json:"previous_total,omitempty"`
	Change        *float64         `json:"change,omitempty"`
	ChangePct     *float64         `json:"change_pct,omitempty"`
	Groups        []BreakdownGroup `json:"groups"`
}

// Breakdown sums cost by the given dimensions, including tax and adjustments. Rows before start
// are the previous period; they are reported only when compare is set.
func Breakdown(rows []CostRow, groupBy []string, start time.Time, compare bool) (BreakdownResult, error) {
	res := BreakdownResult{GroupBy: groupBy, Groups: []BreakdownGroup{}}
	for i, d := range groupBy {
		if d != "day" && d != "month" && d != "charge_type" && !validDimension(d) {
			return res, fmt.Errorf("unknown dimension %q (use service, project, sku, region, resource, day, month, charge_type or label:<key>)", d)
		}
		if slices.Contains(groupBy[:i], d) {
			return res, fmt.Errorf("dimension %q is listed twice", d)
		}
		if compare && (d == "day" || d == "month") {
			return res, fmt.Errorf("dimension %q cannot be compared with a previous period", d)
		}
	}
	groups := map[string]*BreakdownGroup{}
	var previousTotal float64
	for _, r := range rows {
		if !finite(r.Cost) {
			return res, fmt.Errorf("cost on %s is not a finite number", r.Day.Format(dayLayout))
		}
		before := r.Day.Before(start)
		if before && !compare {
			continue
		}
		values := make([]string, len(groupBy))
		for i, d := range groupBy {
			switch d {
			case "day":
				values[i] = r.Day.Format(dayLayout)
			case "month":
				values[i] = r.Day.Format("2006-01")
			case "charge_type":
				values[i] = r.ChargeType
			default:
				values[i] = dimensionValue(r, d)
			}
		}
		id := strings.Join(values, "\x00")
		g := groups[id]
		if g == nil {
			g = &BreakdownGroup{Key: map[string]string{}}
			for i, d := range groupBy {
				g.Key[d] = values[i]
			}
			groups[id] = g
		}
		if before {
			g.previous += r.Cost
			previousTotal += r.Cost
		} else {
			g.Cost += r.Cost
			res.Total += r.Cost
		}
	}

	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	byTime := len(groupBy) > 0 && (groupBy[0] == "day" || groupBy[0] == "month")
	sort.Slice(ids, func(i, j int) bool {
		a, b := groups[ids[i]], groups[ids[j]]
		if byTime && a.Key[groupBy[0]] != b.Key[groupBy[0]] {
			return a.Key[groupBy[0]] < b.Key[groupBy[0]]
		}
		if a.Cost != b.Cost {
			return a.Cost > b.Cost
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		g := *groups[id]
		g.Pct = pct(g.Cost, res.Total)
		if compare {
			g.PreviousCost, g.Change, g.ChangePct = compareCost(g.Cost, g.previous)
		}
		g.Cost = round2(g.Cost)
		res.Groups = append(res.Groups, g)
	}
	if compare {
		res.PreviousTotal, res.Change, res.ChangePct = compareCost(res.Total, previousTotal)
	}
	res.Total = round2(res.Total)
	return res, nil
}

func compareCost(current, previous float64) (before, change, changePct *float64) {
	p, c := round2(previous), round2(current-previous)
	if p > 0 {
		share := pct(current-previous, previous)
		changePct = &share
	}
	return &p, &c, changePct
}
