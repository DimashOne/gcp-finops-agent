package costdata

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"gcp-finops-agent/internal/finops"
)

const (
	maxGroups = 100 // enough for a full quarter by day

	BreakdownDescription = "Split total spend by service, project, SKU, region, resource, day, month, charge type or label, and optionally compare it with the period before. Read-only and deterministic. This is the only source for \"cost by X\" and total cost questions: groups cover all cost and add up to the total. Works on an uploaded billing file or the configured Cloud Billing BigQuery export, with data status and provenance."
)

type BreakdownInput struct {
	SourceInput
	GroupBy   []string `json:"group_by,omitempty" jsonschema:"One to three of: service, project, sku, region, resource, day, month, charge_type, label:<key>. Default service"`
	Days      int      `json:"days,omitempty" jsonschema:"Length of the period in days, 1 to 92, ending on end_date. Default 30 for BigQuery and the whole file for an upload"`
	StartDate string   `json:"start_date,omitempty" jsonschema:"First day as YYYY-MM-DD; use instead of days"`
	EndDate   string   `json:"end_date,omitempty" jsonschema:"Last day as YYYY-MM-DD; default is the newest complete day"`
	Compare   bool     `json:"compare_previous,omitempty" jsonschema:"Also return the period of the same length just before, and the change per group"`
	Limit     int      `json:"limit,omitempty" jsonschema:"Groups to list, 1 to 100 (default 25). The rest is summed in other_cost"`
}

type BreakdownOutput struct {
	Status finops.Status `json:"status"`
	finops.BreakdownResult
	GroupCount    int        `json:"group_count"`
	OtherCost     float64    `json:"other_cost"` // groups that are not listed
	OtherPrevious *float64   `json:"other_previous_cost,omitempty"`
	PreviousStart string     `json:"previous_start,omitempty"`
	PreviousEnd   string     `json:"previous_end,omitempty"`
	Data          Provenance `json:"data"`
}

func (s *Service) Breakdown(ctx context.Context, sessionID string, in BreakdownInput) (*BreakdownOutput, error) {
	if len(in.GroupBy) == 0 {
		in.GroupBy = []string{"service"}
	}
	if len(in.GroupBy) > 3 {
		return nil, errors.New("group_by takes at most three dimensions")
	}
	if in.Limit == 0 {
		in.Limit = maxListed
	}
	if in.Limit < 1 || in.Limit > maxGroups {
		return nil, fmt.Errorf("limit must be between 1 and %d", maxGroups)
	}
	if in.Days < 0 || in.Days > 92 {
		return nil, errors.New("days must be between 1 and 92")
	}
	if in.Days > 0 && in.StartDate != "" {
		return nil, errors.New("use either days or start_date")
	}
	var start, end time.Time
	for _, d := range []struct {
		text string
		day  *time.Time
	}{{in.StartDate, &start}, {in.EndDate, &end}} {
		if d.text != "" {
			day, err := finops.ParseDay(d.text)
			if err != nil {
				return nil, err
			}
			*d.day = day
		}
	}
	if !start.IsZero() && !end.IsZero() && end.Before(start) {
		return nil, errors.New("end_date is before start_date")
	}
	// Dimensions are checked before a query is paid for.
	if _, err := finops.Breakdown(nil, in.GroupBy, start, in.Compare); err != nil {
		return nil, err
	}

	length := func() int { return int(end.Sub(start).Hours()/24) + 1 }
	window := func(e *Export) (time.Time, time.Time, error) {
		if end.IsZero() {
			end = e.lastCompleteDay()
		}
		if start.IsZero() {
			days := in.Days
			if days == 0 {
				days = 30
			}
			start = end.AddDate(0, 0, 1-days)
		}
		if end.Before(start) {
			return start, end, fmt.Errorf("start_date is after the newest complete day %s; set end_date to read later days", end.Format(time.DateOnly))
		}
		if length() > 92 {
			return start, end, errors.New("a period can have at most 92 days")
		}
		if in.Compare {
			return start.AddDate(0, 0, -length()), end, nil
		}
		return start, end, nil
	}
	rows, data, err := s.load(ctx, sessionID, in.SourceInput, fieldsFor(in.GroupBy), window)
	if err != nil {
		return nil, err
	}
	out := &BreakdownOutput{Status: finops.StatusReady}
	if data.Source == SourceUpload && len(rows) > 0 {
		if end.IsZero() {
			end, _ = finops.ParseDay(data.PeriodEnd)
		}
		if start.IsZero() {
			if start, _ = finops.ParseDay(data.PeriodStart); in.Days > 0 {
				start = end.AddDate(0, 0, 1-in.Days)
			}
		}
	}
	if !start.IsZero() && !end.IsZero() && end.Before(start) {
		return nil, fmt.Errorf("start_date is after the last day in the file, %s", end.Format(time.DateOnly))
	}
	first := start
	if in.Compare {
		first = start.AddDate(0, 0, -length())
	}
	kept, inPeriod := rows[:0], 0 // reuses the memory; only the length of rows is read below
	for _, r := range rows {
		if r.Day.Before(first) || r.Day.After(end) {
			continue
		}
		kept = append(kept, r)
		if !r.Day.Before(start) {
			inPeriod++
		}
	}
	if inPeriod == 0 {
		out.Status = finops.StatusUnavailable
		if len(rows) > 0 {
			data.Warnings = append(data.Warnings, "no cost rows in the requested period; this is missing data, not zero cost")
		}
	} else if in.Compare && len(kept) == inPeriod {
		data.Warnings = append(data.Warnings, "no cost rows in the previous period; the change cannot be judged")
	}
	if data.Source == SourceBigQuery && end.After(s.Export.lastCompleteDay()) {
		data.Warnings = append(data.Warnings, "the period includes recent days; their billing data may still be incomplete")
	}
	if out.BreakdownResult, err = finops.Breakdown(kept, in.GroupBy, start, in.Compare); err != nil {
		return nil, err
	}
	out.GroupCount = len(out.Groups)
	if out.GroupCount > in.Limit {
		listed, before := 0.0, 0.0
		for _, g := range out.Groups[:in.Limit] {
			listed += g.Cost
			if in.Compare {
				before += *g.PreviousCost
			}
		}
		if in.Compare {
			rest := math.Round((*out.PreviousTotal-before)*100) / 100
			out.OtherPrevious = &rest
		}
		out.Groups = out.Groups[:in.Limit]
		out.OtherCost = math.Round((out.Total-listed)*100) / 100
	}
	if !start.IsZero() && !end.IsZero() {
		data.PeriodStart, data.PeriodEnd = start.Format(time.DateOnly), end.Format(time.DateOnly)
		if in.Compare {
			out.PreviousStart = first.Format(time.DateOnly)
			out.PreviousEnd = start.AddDate(0, 0, -1).Format(time.DateOnly)
		}
	}
	out.Data = data
	out.Status = degrade(out.Status, data)
	return out, nil
}
