package costdata

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	demodata "gcp-finops-agent/demo-data"
	"gcp-finops-agent/internal/finops"
	"gcp-finops-agent/internal/policy"
	"gcp-finops-agent/internal/tools/bigquery"
	"gcp-finops-agent/internal/tools/uploads"
)

const session = "s1"

func withFile(t *testing.T, name, content string) *Service {
	t.Helper()
	store := uploads.NewStore()
	if _, err := store.Add(session, name, []byte(content)); err != nil {
		t.Fatal(err)
	}
	return &Service{Uploads: store}
}

func TestDailyDemoFindsTheOneSpike(t *testing.T) {
	out, err := withFile(t, "d.csv", string(demodata.FocusDailySampleCSV)).Anomalies(context.Background(), session, AnomalyInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != finops.StatusReady || out.Day != "2026-11-29" || out.Total != 1 || out.Anomalies[0].Value != "analytics-adhoc" {
		t.Fatalf("got %+v", out)
	}
	if out.Data.Currency != "USD" || out.Data.CostBasis != "EffectiveCost" || out.Data.PeriodEnd != "2026-11-30" {
		t.Fatalf("provenance %+v", out.Data)
	}
}

func TestMonthlyDemoIsNotScored(t *testing.T) {
	out, err := withFile(t, "m.csv", string(demodata.FocusSampleCSV)).Anomalies(context.Background(), session, AnomalyInput{})
	if err != nil || out.Status != finops.StatusUnavailable || out.Total != 0 {
		t.Fatalf("got %+v, %v", out, err)
	}
}

func TestDemoAllocationBalances(t *testing.T) {
	out, err := withFile(t, "d.csv", string(demodata.FocusDailySampleCSV)).Allocation(context.Background(), session, AllocationInput{})
	if err != nil {
		t.Fatal(err)
	}
	if d := out.Allocated + out.Unallocated + out.NonUsage - out.Total; d > .02 || d < -.02 {
		t.Fatalf("does not balance by %v: %+v", d, out)
	}
	if out.NonUsage != 410 || out.UnlabeledCount != 1 || len(out.Hygiene) != 1 || out.OwnerCount != 4 {
		t.Fatalf("got %+v", out)
	}
}

func TestNativeExportRowsUseCreditsAndNestedFields(t *testing.T) {
	svc := withFile(t, "e.json", `{"usage_start_time":"2026-11-01 08:00:00 UTC","cost":10,"currency":"EUR","cost_type":"regular","project":{"id":"p-one"},"service":{"description":"Compute Engine"},"credits":[{"amount":-2},{"amount":-1}],"labels":[{"key":"team","value":"core"}]}
{"usage_start_time":"2026-11-01 09:00:00 UTC","cost":5,"currency":"EUR","cost_type":"tax","project":null,"credits":[],"labels":[]}`)
	out, err := svc.Allocation(context.Background(), session, AllocationInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Total != 12 || out.Owners[0].Cost != 7 || out.NonUsage != 5 || out.Data.Currency != "EUR" {
		t.Fatalf("got %+v", out)
	}
}

func TestUploadProblemsAreVisible(t *testing.T) {
	ctx := context.Background()
	out, err := withFile(t, "x.csv", "date,cost,label_team\n2026-11-01,5,a\nTotal,5,\n").Allocation(ctx, session, AllocationInput{})
	if err != nil || out.Status != finops.StatusPartial || out.Total != 5 || len(out.Data.Warnings) != 1 {
		t.Fatalf("got %+v, %v", out, err)
	}
	for name, content := range map[string]string{
		"mixed currency": "date,cost,currency\n2026-11-01,5,USD\n2026-11-01,5,EUR\n",
		"no cost":        "date,amount\n2026-11-01,5\n",
		"no date":        "when,cost\n2026-11-01,5\n",
	} {
		if _, err := withFile(t, "x.csv", content).Allocation(ctx, session, AllocationInput{}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := (&Service{Uploads: uploads.NewStore()}).Anomalies(ctx, session, AnomalyInput{}); err == nil {
		t.Error("no file and no export: expected an error")
	}
}

func TestParseTable(t *testing.T) {
	std, err := ParseTable("acme-billing.costs.gcp_billing_export_v1_0A1B2C_3D4E5F_6A7B8C")
	if err != nil || std.Detailed {
		t.Fatalf("got %+v, %v", std, err)
	}
	if det, err := ParseTable("acme-billing.costs.gcp_billing_export_resource_v1_0A1B2C_3D4E5F_6A7B8C"); err != nil || !det.Detailed {
		t.Fatalf("got %+v, %v", det, err)
	}
	for _, bad := range []string{
		"", "costs.gcp_billing_export_v1_X", "acme-billing.costs.users", "acme-billing.co`sts.gcp_billing_export_v1_X",
		"acme-billing.costs.gcp_billing_export_v1_X` WHERE 1=1 --", "acme-billing.costs.gcp_billing_export_v1_*",
	} {
		if _, err := ParseTable(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	if e, err := NewExport("", "", "", 0); e != nil || err != nil {
		t.Errorf("unconfigured export: %v, %v", e, err)
	}
	if _, err := NewExport(std.String(), "", "", 0); err == nil {
		t.Error("the paying project must be explicit")
	}
}

// exportFake answers the dry run and one query, and records the SQL.
type exportFake struct {
	sql    string
	params string
	rows   [][]any
	fields []string
}

func (f *exportFake) RoundTrip(r *http.Request) (*http.Response, error) {
	var out any = map[string]any{"statistics": map[string]any{"query": map[string]any{"statementType": "SELECT", "totalBytesProcessed": "42"}}}
	if strings.HasSuffix(r.URL.Path, "/queries") {
		var body struct {
			Query           string          `json:"query"`
			QueryParameters json.RawMessage `json:"queryParameters"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.sql, f.params = body.Query, string(body.QueryParameters)
		var fields, rows []any
		for _, n := range f.fields {
			fields = append(fields, map[string]any{"name": n})
		}
		for _, row := range f.rows {
			var cells []any
			for _, v := range row {
				cells = append(cells, map[string]any{"v": v})
			}
			rows = append(rows, map[string]any{"f": cells})
		}
		out = map[string]any{"jobComplete": true, "totalRows": fmt.Sprint(len(rows)), "schema": map[string]any{"fields": fields}, "rows": rows}
	}
	raw, _ := json.Marshal(out)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw))), Request: r}, nil
}

func liveService(t *testing.T, table string, f *exportFake) *Service {
	t.Helper()
	tb, err := ParseTable(table)
	if err != nil {
		t.Fatal(err)
	}
	return &Service{Uploads: uploads.NewStore(), Export: &Export{
		Table: tb,
		// 03:00 UTC on the 21st is still the 20th in Pacific time, so the 18th is the last complete day.
		Now:    func() time.Time { return time.Date(2026, 11, 21, 3, 0, 0, 0, time.UTC) },
		Client: &bigquery.Client{Project: "acme-finops", Transport: f, Token: func(context.Context) (string, error) { return "t", nil }},
	}}
}

func TestExportAnomalies(t *testing.T) {
	f := &exportFake{fields: []string{"day", "currency", "cost_type", "f_project", "f_service", "net_cost"}}
	for n := range 29 {
		cost := "10"
		if n == 28 {
			cost = "95.5"
		}
		day := time.Date(2026, 10, 21+n, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
		f.rows = append(f.rows, []any{day, "USD", "regular", "acme-prod", "BigQuery", cost})
	}
	out, err := liveService(t, "acme-billing.costs.gcp_billing_export_v1_0A1B2C_3D4E5F_6A7B8C", f).Anomalies(context.Background(), session,
		AnomalyInput{SourceInput: SourceInput{ProjectIDs: []string{"acme-prod"}}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != finops.StatusReady || out.Day != "2026-11-18" || out.Total != 1 || out.Anomalies[0].Dimension != "project" || out.Anomalies[0].Current != 95.5 {
		t.Fatalf("got %+v", out)
	}
	if out.Data.EstimatedBytes != 42 || out.Data.PeriodStart != "2026-10-21" {
		t.Fatalf("provenance %+v", out.Data)
	}
	for _, want := range []string{"_PARTITIONTIME >= TIMESTAMP(@start)", "FROM UNNEST(credits)", "IN UNNEST(@projects)", "`acme-billing.costs.gcp_billing_export_v1_0A1B2C_3D4E5F_6A7B8C`"} {
		if !strings.Contains(f.sql, want) {
			t.Errorf("SQL lacks %q:\n%s", want, f.sql)
		}
	}
	if strings.Contains(f.sql, "resource.") || strings.Contains(f.sql, "acme-prod") {
		t.Errorf("the standard export has no resource, and values must be parameters:\n%s", f.sql)
	}
	if !strings.Contains(f.params, "acme-prod") {
		t.Errorf("params %s", f.params)
	}
}

func TestStaleExportIsNotReportedAsClean(t *testing.T) {
	f := &exportFake{fields: []string{"day", "currency", "cost_type", "f_project", "net_cost"},
		rows: [][]any{{"2026-11-10", "USD", "regular", "acme-prod", "10"}}}
	out, err := liveService(t, "acme-billing.costs.gcp_billing_export_v1_0A1B2C_3D4E5F_6A7B8C", f).Anomalies(context.Background(), session, AnomalyInput{})
	if err != nil || out.Status != finops.StatusUnavailable || len(out.Data.Warnings) == 0 {
		t.Fatalf("got %+v, %v", out, err)
	}
}

func TestExportAllocationReadsLabels(t *testing.T) {
	f := &exportFake{fields: []string{"day", "currency", "cost_type", "f_resource", "f_project", "f_service", "f_labels", "net_cost"},
		rows: [][]any{
			{"2026-10-20", "USD", "regular", "vm-1", "p", "GCE", `[{"key":"team","value":"core"}]`, "70"},
			{"2026-11-18", "USD", "regular", "vm-2", "p", "GCE", `[]`, "30"},
			{"2026-11-18", "USD", "tax", nil, nil, "Invoice", `[]`, "5"},
		}}
	out, err := liveService(t, "acme-billing.costs.gcp_billing_export_resource_v1_0A1B2C_3D4E5F_6A7B8C", f).Allocation(context.Background(), session, AllocationInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != finops.StatusReady || out.Allocated != 70 || out.Unallocated != 30 || out.NonUsage != 5 || out.TopUnlabeled[0].Entity != "p: vm-2" {
		t.Fatalf("got %+v", out)
	}
	if err := policy.ValidateReadOnlySQL(f.sql); err != nil {
		t.Errorf("the job wildcard in a literal must pass the guard: %v", err)
	}
	if !strings.Contains(f.sql, `/jobs)/.+$', r'\1/*')`) {
		t.Errorf("BigQuery jobs must be one scope per project:\n%s", f.sql)
	}
	if !strings.Contains(f.sql, "resource.global_name") {
		t.Errorf("the detailed export must group by resource:\n%s", f.sql)
	}
}

func TestCopyOfExportHasNoIngestionTime(t *testing.T) {
	f := &exportFake{fields: []string{"day", "currency", "cost_type", "f_project", "net_cost"},
		rows: [][]any{{"2026-11-18", "USD", "regular", "acme-prod", "10"}}}
	svc := liveService(t, "acme-billing.costs.gcp_billing_export_v1_0A1B2C_3D4E5F_6A7B8C_history", f)
	if _, err := svc.Anomalies(context.Background(), session, AnomalyInput{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.sql, "_PARTITIONTIME") || !strings.Contains(f.sql, "usage_start_time >= TIMESTAMP(@start)") {
		t.Errorf("a copy partitioned by usage time has no _PARTITIONTIME:\n%s", f.sql)
	}
}

func TestUploadedBigQueryJobsAreOneScope(t *testing.T) {
	const jobs = "//bigquery.googleapis.com/projects/acme/jobs/"
	out, err := withFile(t, "j.csv", "date,cost,resource_name\n2026-11-01,5,"+jobs+"a1\n2026-11-01,7,"+jobs+"b2\n").
		Allocation(context.Background(), session, AllocationInput{})
	if err != nil || len(out.TopUnallocated) != 1 || out.TopUnallocated[0].Entity != jobs+"*" || out.TopUnallocated[0].Cost != 12 {
		t.Fatalf("got %+v, %v", out, err)
	}
}

func TestExportBreakdownAddsUpAndCompares(t *testing.T) {
	f := &exportFake{fields: []string{"day", "currency", "cost_type", "f_service", "net_cost"},
		rows: [][]any{
			{"2026-11-05", "USD", "regular", "BigQuery", "40"},
			{"2026-11-12", "USD", "regular", "BigQuery", "60"},
			{"2026-11-18", "USD", "regular", "Compute Engine", "30"},
			{"2026-11-18", "USD", "tax", "Invoice", "10"},
			{"2026-11-19", "USD", "regular", "BigQuery", "999"}, // not complete yet
		}}
	out, err := liveService(t, "acme-billing.costs.gcp_billing_export_v1_0A1B2C_3D4E5F_6A7B8C", f).Breakdown(context.Background(), session,
		BreakdownInput{Days: 7, Compare: true, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != finops.StatusReady || out.Total != 100 || *out.PreviousTotal != 40 || out.GroupCount != 3 || out.OtherCost != 40 {
		t.Fatalf("got %+v", out)
	}
	if g := out.Groups[0]; g.Key["service"] != "BigQuery" || g.Cost != 60 || g.Pct != 60 || *g.Change != 20 || *g.ChangePct != 50 || *out.ChangePct != 150 || *out.OtherPrevious != 0 {
		t.Fatalf("got %+v", g)
	}
	if out.Data.PeriodStart != "2026-11-12" || out.Data.PeriodEnd != "2026-11-18" || out.PreviousStart != "2026-11-05" || out.PreviousEnd != "2026-11-11" {
		t.Fatalf("periods %+v, %s to %s", out.Data, out.PreviousStart, out.PreviousEnd)
	}
	if !strings.Contains(f.params, "2026-11-05") {
		t.Errorf("the query must start at the previous period: %s", f.params)
	}
}

func TestBreakdownOfUploads(t *testing.T) {
	svc := withFile(t, "u.csv", "date,cost,service\n2026-10-31,5,A\n2026-11-01,7,B\n2026-11-02,-2,B\n")
	out, err := svc.Breakdown(context.Background(), session, BreakdownInput{GroupBy: []string{"month", "service"}})
	if err != nil || out.Total != 10 || len(out.Groups) != 2 || out.Groups[0].Key["month"] != "2026-10" || out.Groups[1].Cost != 5 {
		t.Fatalf("got %+v, %v", out, err)
	}
	out, err = svc.Breakdown(context.Background(), session, BreakdownInput{StartDate: "2026-12-01", EndDate: "2026-12-05"})
	if err != nil || out.Status != finops.StatusUnavailable || len(out.Data.Warnings) == 0 {
		t.Fatalf("no data must not look like zero cost: %+v, %v", out, err)
	}
	for name, in := range map[string]BreakdownInput{
		"unknown dimension": {GroupBy: []string{"team"}},
		"repeated":          {GroupBy: []string{"service", "service"}},
		"four":              {GroupBy: []string{"service", "sku", "region", "project"}},
		"compare by day":    {GroupBy: []string{"day"}, Compare: true},
		"days and start":    {Days: 3, StartDate: "2026-11-01"},
		"reversed":          {StartDate: "2026-11-02", EndDate: "2026-11-01"},
		"after the data":    {StartDate: "2026-11-05"},
	} {
		if _, err := svc.Breakdown(context.Background(), session, in); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}
