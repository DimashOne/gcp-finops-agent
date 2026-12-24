package uploads

import (
	"bytes"
	"math"
	"testing"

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
