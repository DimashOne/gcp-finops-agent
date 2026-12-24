package finops

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// DefaultAnomalyDimensions run from the most specific scope to the broadest.
var DefaultAnomalyDimensions = []string{"resource", "project", "service"}

// AnomalyOptions tunes detection. Zero values select the defaults.
type AnomalyOptions struct {
	// Day is the day to evaluate. When zero, the newest complete day in the data is used.
	Day time.Time
	// IncludeNewestDay treats the newest day as complete. Billing data lags, so by default it is dropped.
	IncludeNewestDay bool
	Dimensions       []string // resource, sku, project, service, region or label:<key>
	BaselineDays     int      // default 28
	MinBaselineDays  int      // default 7; scopes with fewer observed days are listed, not scored
	Sigma            float64  // default 3
	MinDelta         float64  // default 5, in the billing currency
	WeekOverWeek     float64  // default 1.5
}

func (o *AnomalyOptions) setDefaults() {
	if len(o.Dimensions) == 0 {
		o.Dimensions = DefaultAnomalyDimensions
	}
	if o.BaselineDays <= 0 {
		o.BaselineDays = 28
	}
	if o.MinBaselineDays <= 0 {
		o.MinBaselineDays = 7
	}
	if o.Sigma <= 0 {
		o.Sigma = 3
	}
	if o.MinDelta <= 0 {
		o.MinDelta = 5
	}
	if o.WeekOverWeek <= 0 {
		o.WeekOverWeek = 1.5
	}
}

type Scope struct {
	Dimension string `json:"dimension"`
	Value     string `json:"value"`
}

// Anomaly is one cost spike at its most specific scope.
type Anomaly struct {
	Scope
	Kind                 string   `json:"kind"`     // spike | new_spend
	Triggers             []string `json:"triggers"` // baseline | wow | new_spend
	Current              float64  `json:"current"`
	BaselineMean         float64  `json:"baseline_mean"`
	BaselineStdDev       float64  `json:"baseline_stddev"`
	Delta                float64  `json:"delta_vs_baseline"`
	DeltaPct             *float64 `json:"delta_vs_baseline_pct,omitempty"`
	WeekOverWeekDelta    *float64 `json:"delta_vs_last_week,omitempty"`
	Impact               float64  `json:"impact"`
	BaselineDaysObserved int      `json:"baseline_days_observed"`
	// TopChanges shows which services (or projects, for a service) moved the cost, largest increase first.
	TopChanges []Change `json:"top_changes,omitempty"`
	// Excludes lists narrower anomalies whose rows were removed from these figures.
	Excludes []Scope `json:"excludes,omitempty"`

	rows map[int]struct{}
}

// Change is one part of an anomaly. Its mean covers the same baseline days as the anomaly.
type Change struct {
	Scope
	Current      float64 `json:"current"`
	BaselineMean float64 `json:"baseline_mean"`
	Delta        float64 `json:"delta_vs_baseline"`
}

// HistoryGap is a scope that costs at least MinDelta and whose baseline is too short or has missing days.
type HistoryGap struct {
	Scope
	Current      float64 `json:"current"` // cost on the evaluated day
	ObservedDays int     `json:"observed_days"`
	Scored       bool    `json:"scored"`
}

type AnomalyResult struct {
	Status       Status       `json:"status"`
	Reason       string       `json:"reason,omitempty"`
	Day          string       `json:"evaluated_day,omitempty"`
	BaselineDays int          `json:"baseline_days"`
	Anomalies    []Anomaly    `json:"anomalies"`
	Gaps         []HistoryGap `json:"history_gaps,omitempty"`
}

const maxDimensions = 8

func validDimension(d string) bool {
	switch d {
	case "resource", "sku", "project", "service", "region":
		return true
	}
	key, ok := strings.CutPrefix(d, "label:")
	return ok && key != ""
}

func dimensionValue(r CostRow, d string) string {
	switch d {
	case "resource":
		return r.Resource
	case "sku":
		return r.SKU
	case "project":
		return r.Project
	case "service":
		return r.Service
	case "region":
		return r.Region
	}
	v, _ := lookupLabel(r.Labels, strings.TrimPrefix(d, "label:"))
	return v
}

func specificity(d string) int {
	switch d {
	case "resource":
		return 0
	case "sku":
		return 1
	case "project":
		return 2
	case "service":
		return 3
	}
	return 4
}

// DetectAnomalies compares one day with its trailing baseline and with the same weekday a week before.
//
// A scope spikes when the day exceeds mean + sigma*stddev, or is at least WeekOverWeek times last
// week, and the absolute change clears MinDelta. Days without rows are left out of the baseline:
// missing data is not proof of zero spend. Each spike is reported once, at its most specific scope;
// a broader scope is kept only if its remaining rows still spike.
func DetectAnomalies(rows []CostRow, opts AnomalyOptions) (AnomalyResult, error) {
	opts.setDefaults()
	res := AnomalyResult{BaselineDays: opts.BaselineDays, Anomalies: []Anomaly{}}
	if len(opts.Dimensions) > maxDimensions {
		return res, fmt.Errorf("at most %d dimensions can be checked at once", maxDimensions)
	}
	for i, d := range opts.Dimensions {
		if slices.Contains(opts.Dimensions[:i], d) {
			return res, fmt.Errorf("dimension %q is listed twice", d)
		}
		if !validDimension(d) {
			return res, fmt.Errorf("unknown dimension %q (use resource, sku, project, service, region or label:<key>)", d)
		}
	}

	usage := make([]CostRow, 0, len(rows))
	for _, r := range rows {
		if !finite(r.Cost) {
			return res, fmt.Errorf("cost on %s is not a finite number", r.Day.Format(dayLayout))
		}
		if r.IsUsage() {
			usage = append(usage, r)
		}
	}
	if len(usage) == 0 {
		res.Status, res.Reason = StatusUnavailable, "no usage cost rows were supplied"
		return res, nil
	}

	day := opts.Day
	if day.IsZero() {
		day = newestCompleteDay(usage, opts.IncludeNewestDay)
	}
	res.Day = day.Format(dayLayout)

	groups := make(map[Scope][]int)
	evaluated := false
	var usageDays = map[time.Time]struct{}{}
	for i, r := range usage {
		usageDays[r.Day] = struct{}{}
		evaluated = evaluated || r.Day.Equal(day)
		for _, d := range opts.Dimensions {
			if v := dimensionValue(r, d); v != "" {
				groups[Scope{d, v}] = append(groups[Scope{d, v}], i)
			}
		}
	}
	if !evaluated {
		res.Status, res.Reason = StatusUnavailable, "no cost rows exist for the evaluated day"
		return res, nil
	}
	if len(groups) == 0 {
		res.Status, res.Reason = StatusUnavailable, "rows carry none of the requested dimensions"
		return res, nil
	}

	var found []Anomaly
	scored := 0
	for scope, idx := range groups {
		totals := dailyTotals(usage, idx)
		current, active := totals[day]
		if !active {
			continue
		}
		observed := len(baseline(totals, day, opts.BaselineDays))
		enough := observed >= opts.MinBaselineDays
		// Below MinDelta no history could turn the scope into a finding, so the gap does not matter.
		if observed < opts.BaselineDays && current >= opts.MinDelta {
			res.Gaps = append(res.Gaps, HistoryGap{Scope: scope, Current: round2(current), ObservedDays: observed, Scored: enough})
		}
		if !enough {
			continue
		}
		scored++
		if a, ok := score(totals, scope, day, opts); ok {
			a.rows = make(map[int]struct{}, len(idx))
			for _, i := range idx {
				a.rows[i] = struct{}{}
			}
			found = append(found, a)
		}
	}

	sort.Slice(found, func(i, j int) bool {
		a, b := found[i], found[j]
		if sa, sb := specificity(a.Dimension), specificity(b.Dimension); sa != sb {
			return sa < sb
		}
		return lessByImpact(a, b)
	})
	reportedIn := make(map[int][]int) // row to the anomalies that include it
	for _, a := range found {
		var excludes []Scope
		counted := slices.Sorted(maps.Keys(a.rows)) // float sums depend on order; keep them reproducible
		overlaps := map[int]struct{}{}
		for _, i := range counted {
			for _, prior := range reportedIn[i] {
				overlaps[prior] = struct{}{}
			}
		}
		for _, prior := range slices.Sorted(maps.Keys(overlaps)) {
			excludes = append(excludes, res.Anomalies[prior].Scope)
		}
		if len(excludes) > 0 {
			counted = slices.DeleteFunc(counted, func(i int) bool { return len(reportedIn[i]) > 0 })
			totals := dailyTotals(usage, counted)
			if len(baseline(totals, day, opts.BaselineDays)) < opts.MinBaselineDays {
				continue
			}
			residual, ok := score(totals, a.Scope, day, opts)
			if !ok {
				continue
			}
			residual.Excludes, residual.rows = excludes, a.rows
			a = residual
		}
		a.TopChanges = topChanges(usage, counted, a, day, opts.BaselineDays)
		for i := range a.rows {
			reportedIn[i] = append(reportedIn[i], len(res.Anomalies))
		}
		res.Anomalies = append(res.Anomalies, a)
	}
	sort.Slice(res.Anomalies, func(i, j int) bool { return lessByImpact(res.Anomalies[i], res.Anomalies[j]) })
	sort.Slice(res.Gaps, func(i, j int) bool {
		a, b := res.Gaps[i], res.Gaps[j]
		if a.Current != b.Current {
			return a.Current > b.Current // new expensive resources first
		}
		if a.ObservedDays != b.ObservedDays {
			return a.ObservedDays < b.ObservedDays
		}
		if a.Dimension != b.Dimension {
			return specificity(a.Dimension) < specificity(b.Dimension) ||
				specificity(a.Dimension) == specificity(b.Dimension) && a.Dimension < b.Dimension
		}
		return a.Value < b.Value
	})

	switch {
	case scored == 0:
		res.Status = StatusUnavailable
		res.Reason = fmt.Sprintf("no scope has %d days of history before %s (the data covers %d distinct days); detection needs daily rows",
			opts.MinBaselineDays, res.Day, len(usageDays))
	case len(res.Gaps) > 0:
		res.Status = StatusPartial
		res.Reason = "some scopes have an incomplete baseline: scored ones were checked on fewer days, the others were not checked"
	default:
		res.Status = StatusReady
	}
	return res, nil
}

func newestCompleteDay(rows []CostRow, includeNewest bool) time.Time {
	var newest, previous time.Time
	for _, r := range rows {
		switch {
		case r.Day.After(newest):
			newest, previous = r.Day, newest
		case r.Day.Before(newest) && r.Day.After(previous):
			previous = r.Day
		}
	}
	if includeNewest || previous.IsZero() {
		return newest
	}
	return previous
}

func dailyTotals(rows []CostRow, idx []int) map[time.Time]float64 {
	totals := make(map[time.Time]float64)
	for _, i := range idx {
		totals[rows[i].Day] += rows[i].Cost
	}
	return totals
}

func baseline(totals map[time.Time]float64, day time.Time, days int) []float64 {
	var out []float64
	for n := 1; n <= days; n++ {
		if v, ok := totals[day.AddDate(0, 0, -n)]; ok {
			out = append(out, v)
		}
	}
	return out
}

func score(totals map[time.Time]float64, scope Scope, day time.Time, opts AnomalyOptions) (Anomaly, bool) {
	current := totals[day]
	if current <= 0 {
		return Anomaly{}, false
	}
	base := baseline(totals, day, opts.BaselineDays)
	if len(base) == 0 {
		return Anomaly{}, false
	}
	var sum float64
	hasSpend := false
	for _, v := range base {
		sum += v
		hasSpend = hasSpend || v > 0
	}
	mean := sum / float64(len(base))
	var sq float64
	for _, v := range base {
		sq += (v - mean) * (v - mean)
	}
	std := math.Sqrt(sq / float64(len(base)))
	lastWeek, hasLastWeek := totals[day.AddDate(0, 0, -7)]

	kind := "spike"
	var triggers []string
	if !hasSpend {
		if current >= opts.MinDelta {
			kind, triggers = "new_spend", []string{"new_spend"}
		}
	} else {
		if current > mean+opts.Sigma*std && current-mean >= opts.MinDelta {
			triggers = append(triggers, "baseline")
		}
		if hasLastWeek && lastWeek > 0 && current >= lastWeek*opts.WeekOverWeek && current-lastWeek >= opts.MinDelta {
			triggers = append(triggers, "wow")
		}
	}
	if len(triggers) == 0 {
		return Anomaly{}, false
	}

	a := Anomaly{
		Scope: scope, Kind: kind, Triggers: triggers,
		Current: round2(current), BaselineMean: round2(mean), BaselineStdDev: round2(std),
		Delta: round2(current - mean), Impact: round2(current - mean), BaselineDaysObserved: len(base),
	}
	if mean > 0 {
		p := pct(current-mean, mean)
		a.DeltaPct = &p
	}
	if hasLastWeek {
		w := round2(current - lastWeek)
		a.WeekOverWeekDelta = &w
		a.Impact = math.Max(a.Impact, w)
	}
	return a, true
}

const maxChanges = 3

func topChanges(rows []CostRow, idx []int, a Anomaly, day time.Time, days int) []Change {
	by := "service"
	switch a.Dimension {
	case "resource":
		return nil // already the narrowest scope
	case "service":
		by = "project"
	}
	first := day.AddDate(0, 0, -days)
	current, before := map[string]float64{}, map[string]float64{}
	for _, i := range idx {
		r := rows[i]
		v := dimensionValue(r, by)
		switch {
		case v == "":
		case r.Day.Equal(day):
			current[v] += r.Cost
		case r.Day.Before(day) && !r.Day.Before(first):
			before[v] += r.Cost
		}
	}
	var out []Change
	for v, c := range current {
		mean := before[v] / float64(a.BaselineDaysObserved)
		if d := round2(c - mean); d > 0 {
			out = append(out, Change{Scope{by, v}, round2(c), round2(mean), d})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Delta > out[j].Delta || out[i].Delta == out[j].Delta && out[i].Value < out[j].Value
	})
	return out[:min(len(out), maxChanges)]
}

func lessByImpact(a, b Anomaly) bool {
	if a.Impact != b.Impact {
		return a.Impact > b.Impact
	}
	if sa, sb := specificity(a.Dimension), specificity(b.Dimension); sa != sb {
		return sa < sb
	}
	if a.Dimension != b.Dimension {
		return a.Dimension < b.Dimension
	}
	return a.Value < b.Value
}
