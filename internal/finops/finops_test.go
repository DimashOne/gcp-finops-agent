package finops

import (
	"math"
	"reflect"
	"testing"
	"time"
)

var today = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

func point(service, resource string, cost float64, ago int) CostRow {
	return CostRow{Day: today.AddDate(0, 0, -ago), Cost: cost, Service: service, Resource: resource, Project: "p1"}
}

func series(service, resource string, cost float64, from, days int) []CostRow {
	var out []CostRow
	for ago := from; ago < from+days; ago++ {
		out = append(out, point(service, resource, cost, ago))
	}
	return out
}

func detect(t *testing.T, rows []CostRow, o AnomalyOptions) AnomalyResult {
	t.Helper()
	if o.Day.IsZero() {
		o.Day = today
	}
	res, err := DetectAnomalies(rows, o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

var byService = AnomalyOptions{Dimensions: []string{"service"}}

func TestSpikeHasExpectedFigures(t *testing.T) {
	res := detect(t, append(series("Run", "r", 10, 1, 28), point("Run", "r", 100, 0)), byService)
	if res.Status != StatusReady || len(res.Anomalies) != 1 {
		t.Fatalf("got %+v", res)
	}
	a := res.Anomalies[0]
	if a.Kind != "spike" || a.Current != 100 || a.BaselineMean != 10 || a.Delta != 90 || *a.DeltaPct != 900 {
		t.Fatalf("got %+v", a)
	}
	if !reflect.DeepEqual(a.Triggers, []string{"baseline", "wow"}) {
		t.Fatalf("triggers %v", a.Triggers)
	}
}

func TestQuietSeriesAreNotFlagged(t *testing.T) {
	flat := series("Steady", "r", 25, 0, 29)
	tiny := append(series("Tiny", "t", 0.5, 1, 28), point("Tiny", "t", 2, 0)) // below MinDelta
	if res := detect(t, append(flat, tiny...), byService); len(res.Anomalies) != 0 || res.Status != StatusReady {
		t.Fatalf("got %+v", res)
	}
}

func TestZeroHistoryIsNewSpend(t *testing.T) {
	res := detect(t, append(series("New", "r", 0, 1, 28), point("New", "r", 40, 0)), byService)
	if len(res.Anomalies) != 1 || res.Anomalies[0].Kind != "new_spend" || res.Anomalies[0].DeltaPct != nil {
		t.Fatalf("got %+v", res)
	}
}

func TestMissingHistoryIsReportedNotScored(t *testing.T) {
	res := detect(t, append(series("Short", "r", 10, 1, 3), point("Short", "r", 100, 0)), byService)
	if res.Status != StatusUnavailable || len(res.Anomalies) != 0 {
		t.Fatalf("got %+v", res)
	}
	if len(res.Gaps) != 1 || res.Gaps[0].ObservedDays != 3 || res.Gaps[0].Scored {
		t.Fatalf("gaps %+v", res.Gaps)
	}
}

func TestNewResourceInStableServiceIsVisible(t *testing.T) {
	rows := []CostRow{point("GCE", "gpu-new", 300, 0), point("GCE", "aaa-churned-node", 1, 0)}
	for ago := range 29 { // normal noise hides the new resource at project and service level
		rows = append(rows, point("GCE", "fleet", 5000+200*float64(ago%2), ago))
	}
	res := detect(t, rows, AnomalyOptions{})
	if len(res.Anomalies) != 0 || res.Status != StatusPartial {
		t.Fatalf("got %+v", res)
	}
	if g := res.Gaps[0]; g.Value != "gpu-new" || g.Current != 300 || g.Scored {
		t.Fatalf("the new resource must lead the gaps: %+v", res.Gaps)
	}
}

func TestMissingDaysAreNotZero(t *testing.T) {
	res := detect(t, append(series("Gappy", "r", 10, 1, 10), point("Gappy", "r", 100, 0)), byService)
	if res.Status != StatusPartial || len(res.Anomalies) != 1 || res.Anomalies[0].BaselineMean != 10 {
		t.Fatalf("got %+v", res)
	}
}

func TestMonthlyRowsAreUnavailable(t *testing.T) {
	rows := []CostRow{
		{Day: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), Cost: 100, Service: "Run"},
		{Day: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Cost: 900, Service: "Run"},
	}
	res, err := DetectAnomalies(rows, AnomalyOptions{IncludeNewestDay: true})
	if err != nil || res.Status != StatusUnavailable || res.Reason == "" {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestCreepIsCaughtByWeekOverWeek(t *testing.T) {
	values := []float64{8, 9, 9, 10, 11, 12, 10, 12, 13, 14, 13, 15, 16, 14, 15, 17, 18, 16, 17, 19, 20, 18, 19, 21, 22, 20, 21, 23}
	rows := []CostRow{point("Creep", "r", 16, 0)}
	for i, v := range values {
		rows = append(rows, point("Creep", "r", v, i+1))
	}
	res := detect(t, rows, byService)
	if len(res.Anomalies) != 1 || !reflect.DeepEqual(res.Anomalies[0].Triggers, []string{"wow"}) {
		t.Fatalf("got %+v", res)
	}
}

func TestOneSpikeIsReportedOnceAtTheNarrowestScope(t *testing.T) {
	rows := append(series("GCE", "hot", 10, 1, 28), point("GCE", "hot", 100, 0))
	rows = append(rows, series("GCE", "quiet", 50, 0, 29)...)
	res := detect(t, rows, AnomalyOptions{})
	if len(res.Anomalies) != 1 || res.Anomalies[0].Scope != (Scope{"resource", "hot"}) {
		t.Fatalf("got %+v", res.Anomalies)
	}
}

func TestBroaderScopeKeepsOnlyItsOwnSpike(t *testing.T) {
	rows := append(series("GCE", "hot", 10, 1, 28), point("GCE", "hot", 100, 0))
	for _, n := range "0123456789" {
		id := "s" + string(n)
		rows = append(rows, series("GCS", id, 1, 1, 28)...)
		rows = append(rows, point("GCS", id, 4, 0)) // each is under MinDelta, together they are not
	}
	res := detect(t, rows, AnomalyOptions{})
	if len(res.Anomalies) != 2 {
		t.Fatalf("got %+v", res.Anomalies)
	}
	b := res.Anomalies[1]
	if b.Dimension != "project" || b.Current != 40 || b.Impact != 30 || !reflect.DeepEqual(b.Excludes, []Scope{{"resource", "hot"}}) {
		t.Fatalf("got %+v", b)
	}
}

func TestRankingIsByMoneyNotPercent(t *testing.T) {
	rows := append(series("Big", "b", 100, 1, 28), point("Big", "b", 300, 0))
	rows = append(rows, append(series("Small", "s", 5, 1, 28), point("Small", "s", 60, 0))...)
	res := detect(t, rows, byService)
	if len(res.Anomalies) != 2 || res.Anomalies[0].Value != "Big" {
		t.Fatalf("got %+v", res.Anomalies)
	}
}

func TestNewestPartialDayIsSkipped(t *testing.T) {
	rows := append(series("Run", "r", 10, 2, 28), point("Run", "r", 100, 1), point("Run", "r", 3, 0))
	res, err := DetectAnomalies(rows, byService)
	if err != nil || res.Day != "2026-11-19" || len(res.Anomalies) != 1 || res.Anomalies[0].Current != 100 {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestTaxIsNotASpikeAndBadCostIsRejected(t *testing.T) {
	rows := series("Run", "r", 10, 0, 29)
	tax := point("Run", "r", 500, 0)
	tax.ChargeType = "tax"
	if res := detect(t, append(rows, tax), byService); len(res.Anomalies) != 0 {
		t.Fatalf("got %+v", res.Anomalies)
	}
	if _, err := DetectAnomalies(append(rows, point("Run", "r", math.NaN(), 1)), byService); err == nil {
		t.Fatal("NaN cost must be rejected")
	}
	if _, err := DetectAnomalies(rows, AnomalyOptions{Dimensions: []string{"meter"}}); err == nil {
		t.Fatal("unknown dimension must be rejected")
	}
}

func labeled(resource string, cost float64, kv ...string) CostRow {
	r := CostRow{Day: today, Cost: cost, Project: "p", Resource: resource, Labels: map[string]string{}}
	for i := 0; i+1 < len(kv); i += 2 {
		r.Labels[kv[i]] = kv[i+1]
	}
	return r
}

func allocate(t *testing.T, key string, rows ...CostRow) AllocationResult {
	t.Helper()
	res, err := Allocate(rows, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestAllocationKeepsUnownedCostExplicit(t *testing.T) {
	tax := CostRow{Day: today, Cost: 9, ChargeType: "tax"}
	res := allocate(t, "team",
		labeled("a", 100, "team", "payments"), labeled("b", 40, "team", "payments"),
		labeled("c", 60, "team", "search"), labeled("d", 300, "env", "dev"), labeled("e", 31), tax)
	if res.Total != 540 || res.Allocated != 200 || res.Unallocated != 331 || res.NonUsage != 9 || res.Unlabeled != 31 {
		t.Fatalf("got %+v", res)
	}
	want := []OwnerCost{{"payments", 140, 25.9, 2}, {"search", 60, 11.1, 1}}
	if !reflect.DeepEqual(res.Owners, want) {
		t.Fatalf("owners %+v", res.Owners)
	}
	if res.TopUnallocated[0] != (EntityCost{"p: d", 300}) || len(res.TopUnlabeled) != 1 || res.TopUnlabeled[0].Entity != "p: e" {
		t.Fatalf("got %+v / %+v", res.TopUnallocated, res.TopUnlabeled)
	}
}

func TestLabelSpellingsAreMergedAndFlagged(t *testing.T) {
	res := allocate(t, "cost-center",
		labeled("a", 100, "cost_center", "Prod"), labeled("b", 60, "CostCenter", "prod"), labeled("c", 10, "cost-center", "PROD"))
	if len(res.Owners) != 1 || res.Owners[0].Owner != "Prod" || res.Owners[0].Cost != 170 || res.Unallocated != 0 {
		t.Fatalf("got %+v", res.Owners)
	}
	if len(res.Hygiene) != 1 || len(res.Hygiene[0].Variants) != 3 || res.Hygiene[0].Cost != 170 {
		t.Fatalf("hygiene %+v", res.Hygiene)
	}
}

func TestInventoryAndRecommendedCoverage(t *testing.T) {
	res := allocate(t, "team", labeled("a", 100, "team", "pay", "env", "prod"), labeled("b", 40, "env", "dev"), labeled("c", 60, "foo", "bar"))
	var keys []string
	for _, l := range res.Inventory {
		keys = append(keys, l.Key)
	}
	if !reflect.DeepEqual(keys, []string{"env", "team", "foo"}) || res.Inventory[0].Cost != 140 {
		t.Fatalf("inventory %+v", res.Inventory)
	}
	if !res.Recommended[0].Present || res.Recommended[0].Pct != 50 || res.Recommended[2].Present {
		t.Fatalf("recommended %+v", res.Recommended)
	}
}

func TestMidPeriodRelabelSplitsCost(t *testing.T) {
	res := allocate(t, "team", labeled("a", 70, "team", "old"), labeled("a", 30, "team", "new"))
	if len(res.Owners) != 2 || res.Owners[0].Cost != 70 || res.Owners[1].Cost != 30 {
		t.Fatalf("got %+v", res.Owners)
	}
}

func TestSingleCurrency(t *testing.T) {
	if c, err := SingleCurrency([]CostRow{{Currency: "EUR"}, {}}); err != nil || c != "EUR" {
		t.Fatalf("got %q, %v", c, err)
	}
	if _, err := SingleCurrency([]CostRow{{Currency: "EUR"}, {Currency: "USD"}}); err == nil {
		t.Fatal("mixed currencies must be rejected")
	}
}

func TestCheapScopesDoNotMakeTheResultPartial(t *testing.T) {
	rows := append(series("Main", "r", 10, 1, 28), point("Main", "r", 10, 0), point("Cheap", "c", 0.03, 0))
	if res := detect(t, rows, byService); res.Status != StatusReady || len(res.Gaps) != 0 {
		t.Fatalf("got %+v", res)
	}
}

func TestTopChangesNameWhatMovedTheRemainder(t *testing.T) {
	var rows []CostRow
	for ago := 1; ago <= 28; ago++ {
		rows = append(rows, point("BigQuery", "jobs", 50, ago), point("Scanner", "", 5, ago), point("Storage", "", 1, ago))
	}
	rows = append(rows, point("BigQuery", "jobs", 400, 0), point("Scanner", "", 40, 0), point("Storage", "", 1, 0))
	res := detect(t, rows, AnomalyOptions{Dimensions: []string{"resource", "project"}})
	if len(res.Anomalies) != 2 || res.Anomalies[0].TopChanges != nil {
		t.Fatalf("got %+v", res.Anomalies)
	}
	// BigQuery is already reported at its resource, so it must not explain the project's remainder.
	want := []Change{{Scope{"service", "Scanner"}, 40, 5, 35}}
	if got := res.Anomalies[1].TopChanges; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}
