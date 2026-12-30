package uploads

import (
	"bytes"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/xuri/excelize/v2"
)

func TestStoreCSVFilterGroupAggregateAndSessionIsolation(t *testing.T) {
	t.Parallel()

	csvData := []byte("ServiceName,RegionName,EffectiveCost,TagEnv\n" +
		"Compute Engine,us-central1,1000.50,prod\n" +
		"Compute Engine,us-central1,250.25,dev\n" +
		"Vertex AI,us-central1,3400.00,prod\n" +
		"BigQuery,europe-west1,800.00,prod\n")

	store := NewStore()
	ds, err := store.Add("sess-1", "focus.csv", csvData)
	if err != nil {
		t.Fatalf("Add CSV failed: %v", err)
	}
	if ds.RowCount != 4 {
		t.Fatalf("got %d rows, want 4", ds.RowCount)
	}

	if _, err := store.Query("sess-other", QueryInput{FileID: ds.ID}); err == nil {
		t.Fatal("expected session isolation error for different session")
	}

	out, err := store.Query("sess-1", QueryInput{
		FileID:  ds.ID,
		Filters: []Filter{{Column: "TagEnv", Op: "eq", Value: "prod"}},
		GroupBy: []string{"ServiceName"},
		Aggregations: []Aggregation{
			{Column: "EffectiveCost", Op: "sum", Alias: "total_cost"},
			{Op: "count", Alias: "rows"},
		},
		SortBy:   "total_cost",
		SortDesc: true,
	})
	if err != nil {
		t.Fatalf("Query failed: %v", err)
	}
	if len(out.Rows) != 3 {
		t.Fatalf("got %d groups, want 3", len(out.Rows))
	}
	if out.Rows[0]["ServiceName"] != "Vertex AI" {
		t.Fatalf("top service got %v, want Vertex AI", out.Rows[0]["ServiceName"])
	}
	if math.Abs(out.Rows[0]["total_cost"].(float64)-3400.0) > 0.01 {
		t.Fatalf("top cost got %v, want 3400", out.Rows[0]["total_cost"])
	}
}

func TestStoreXLSXAndParquet(t *testing.T) {
	t.Parallel()

	store := NewStore()

	f := excelize.NewFile()
	_ = f.SetSheetRow("Sheet1", "A1", &[]any{"Service", "Cost"})
	_ = f.SetSheetRow("Sheet1", "A2", &[]any{"Cloud Run", 120.5})
	_ = f.SetSheetRow("Sheet1", "A3", &[]any{"Cloud Run", 79.5})
	var xlsxBuf bytes.Buffer
	if err := f.Write(&xlsxBuf); err != nil {
		t.Fatalf("write xlsx: %v", err)
	}
	dsX, err := store.Add("s1", "costs.xlsx", xlsxBuf.Bytes())
	if err != nil {
		t.Fatalf("Add xlsx failed: %v", err)
	}
	if dsX.RowCount != 2 {
		t.Fatalf("got %d xlsx rows, want 2", dsX.RowCount)
	}

	type billingRow struct {
		Service string  `parquet:"service"`
		Cost    float64 `parquet:"cost"`
	}
	var pqBuf bytes.Buffer
	pw := parquet.NewGenericWriter[billingRow](&pqBuf)
	if _, err := pw.Write([]billingRow{
		{Service: "BigQuery", Cost: 500.0},
		{Service: "BigQuery", Cost: 250.5},
	}); err != nil {
		t.Fatalf("write parquet: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("close parquet: %v", err)
	}
	dsP, err := store.Add("s1", "focus.parquet", pqBuf.Bytes())
	if err != nil {
		t.Fatalf("Add parquet failed: %v", err)
	}
	out, err := store.Query("s1", QueryInput{
		FileID:       dsP.ID,
		GroupBy:      []string{"service"},
		Aggregations: []Aggregation{{Column: "cost", Op: "sum", Alias: "total"}},
	})
	if err != nil {
		t.Fatalf("Query parquet failed: %v", err)
	}
	if math.Abs(out.Rows[0]["total"].(float64)-750.5) > 0.01 {
		t.Fatalf("got parquet sum %v, want 750.5", out.Rows[0]["total"])
	}
}

func TestQueryRefusesWhatItCannotCompute(t *testing.T) {
	s := NewStore()
	ds, err := s.Add("s", "a.csv", []byte("team,cost\na,1\nb,nan\nc,3\nd,3\n"))
	if err != nil {
		t.Fatal(err)
	}
	sum := []Aggregation{{Column: "cost", Op: "sum", Alias: "total"}}
	for name, in := range map[string]QueryInput{
		"operator":           {Filters: []Filter{{Column: "cost", Op: "between", Value: "2"}}, Aggregations: sum},
		"number in a filter": {Filters: []Filter{{Column: "cost", Op: "gt", Value: "two"}}, Aggregations: sum},
		"filter column":      {Filters: []Filter{{Column: "costs", Op: "gt", Value: "2"}}},
		"group column":       {GroupBy: []string{"owner"}},
		"sum column":         {Aggregations: []Aggregation{{Column: "costs", Op: "sum"}}},
		"aggregation":        {Aggregations: []Aggregation{{Column: "cost", Op: "median"}}},
		"sort column":        {SortBy: "costs"},
	} {
		in.FileID = ds.ID
		if out, err := s.Query("s", in); err == nil {
			t.Errorf("unknown %s: got %v, want an error", name, out.Rows)
		}
	}
	for op, want := range map[string]float64{">=": 6, "gte": 6, ">": 6, "<": 1, "<=": 1} {
		out, err := s.Query("s", QueryInput{FileID: ds.ID, Filters: []Filter{{Column: "cost", Op: op, Value: "2"}}, Aggregations: sum})
		if err != nil || out.Rows[0]["total"] != want {
			t.Errorf("%s: %v, %v, want %v", op, out, err, want)
		}
	}
	out, err := s.Query("s", QueryInput{FileID: ds.ID, Aggregations: sum})
	if err != nil || out.Rows[0]["total"] != 7.0 {
		t.Errorf("text such as nan is not a number: %v, %v", out, err)
	}
	out, err = s.Query("s", QueryInput{FileID: ds.ID, Filters: []Filter{{Column: "cost", Op: "gte", Value: "1"}}, SortBy: "cost", SortDesc: true})
	if err != nil || out.Rows[0]["team"] != "c" || out.Rows[1]["team"] != "d" || out.Rows[2]["team"] != "a" {
		t.Errorf("equal values keep their order: %v, %v", out, err)
	}
}

func TestExcelDatesAndMoney(t *testing.T) {
	at := time.Date(2026, 11, 2, 5, 30, 0, 0, time.UTC)
	f := excelize.NewFile()
	columns := []struct {
		name, format string
		value, want  any
	}{
		{"date", "mm-dd-yy", at.Truncate(24 * time.Hour), "2026-11-02"},
		{"time", "m/d/yy hh:mm", at, "2026-11-02T05:30:00Z"},
		{"month name", "dd mmm yyyy", at.Truncate(24 * time.Hour), "2026-11-02"},
		{"month", "yyyy-mm", at.Truncate(24 * time.Hour), "2026-11-02"},
		{"compact", "yyyymmdd", at.Truncate(24 * time.Hour), "2026-11-02"},
		{"month first", "m/yyyy", at.Truncate(24 * time.Hour), "2026-11-02"},
		{"year", "yyyy", at.Truncate(24 * time.Hour), "2026-11-02"},
		{"day", "m/d", at.Truncate(24 * time.Hour), "2026-11-02"},
		{"half", "#/#", 0.5, 0.5},
		{"duration", "[h]:mm", 1.5, "36:00"},
		{"rounded", "0", 1.6, 1.6},
		{"like a year", "0", 2026.4, 2026.4},
		{"usd", "$#,##0.00", 1234.5678, 1234.5678},
		{"eur", "#,##0.00 [$€-407]", 1234.5678, 1234.5678},
		{"percent", "0.00%", 0.123456, 0.123456},
		{"account", "General", 123456789012.0, 123456789012.0},
		{"code", "0000", 42, "0042"},
		{"text", "General", "0042", "0042"},
		{"flag", "General", true, "TRUE"},
	}
	for i, c := range columns {
		cell, _ := excelize.CoordinatesToCellName(i+1, 2)
		style, err := f.NewStyle(&excelize.Style{CustomNumFmt: &c.format})
		head, _ := excelize.CoordinatesToCellName(i+1, 1)
		if err := errors.Join(err, f.SetCellValue("Sheet1", head, c.name), f.SetCellValue("Sheet1", cell, c.value), f.SetCellStyle("Sheet1", cell, cell, style)); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if err := f.Write(&b); err != nil {
		t.Fatal(err)
	}
	ds, err := NewStore().Add("s", "a.xlsx", b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range columns {
		if got := ds.Rows[0][c.name]; got != c.want {
			t.Errorf("%s: got %v (%T), want %v", c.name, got, got, c.want)
		}
	}
}

// The file comes from pyarrow, the usual writer of billing exports in Parquet.
func TestParquetTypes(t *testing.T) {
	data, err := os.ReadFile("testdata/types.parquet")
	if err != nil {
		t.Fatal(err)
	}
	ds, err := NewStore().Add("s", "types.parquet", data)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]any{
		"usage_date": "2026-11-02", "at": "2026-11-02T05:00:00Z", "at_ns": "2026-11-02T05:00:00Z", "cost": 1.25,
		"team": "web", "tags": map[string]any{"team": "web"}, "labels": []any{map[string]any{"key": "team", "value": "web"}},
		"details": map[string]any{"day": "2026-11-02"}, "nothing": nil,
	} {
		if got := ds.Rows[1][name]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v (%T), want %v", name, got, got, want)
		}
	}
}

func TestMoneyInText(t *testing.T) {
	for in, want := range map[string]float64{
		"$1,234.50": 1234.5, "-$5.00": -5, "$-5.00": -5, "($5.00)": -5, "€ 12": 12, "12.5 €": 12.5, "1,234,567": 1234567, " 7 ": 7, "1e3": 1000,
	} {
		if got, ok := Number(in); !ok || got != want {
			t.Errorf("%q = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"1.234,50", "12,50", "1,23", "($5", "5)", "abc", "", "$", "2026-11-02"} {
		if got, ok := Number(in); ok {
			t.Errorf("%q must not be a number, got %v", in, got)
		}
	}
	s := NewStore()
	ds, err := s.Add("s", "a.csv", []byte("cost\n10\n($4.00)\n\"12,50\"\n\"\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Query("s", QueryInput{FileID: ds.ID, Aggregations: []Aggregation{{Column: "cost", Op: "sum", Alias: "total"}}})
	if err != nil || out.Rows[0]["total"] != 6.0 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "1 of") {
		t.Errorf("got %+v, %v", out, err)
	}
}
