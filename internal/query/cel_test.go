package query

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestEvalCELCalculatorAndAggregation(t *testing.T) {
	t.Parallel()

	got, err := EvalCEL(t.Context(), "round2(0.031611 * 730.0 * 4.0)", nil)
	if err != nil {
		t.Fatalf("EvalCEL calculator failed: %v", err)
	}
	f, ok := got.(float64)
	if !ok || math.Abs(f-92.30) > 0.02 {
		t.Fatalf("got %v, want ~92.30", got)
	}

	payload := map[string]any{
		"items": []any{
			map[string]any{"service": "Compute Engine", "cost": 1200.5},
			map[string]any{"service": "BigQuery", "cost": 450.25},
			map[string]any{"service": "Compute Engine", "cost": 300.0},
		},
	}
	total, err := EvalCEL(t.Context(), "sum(data.items.filter(x, x.service == 'Compute Engine').map(x, x.cost))", payload)
	if err != nil {
		t.Fatalf("EvalCEL sum failed: %v", err)
	}
	if math.Abs(total.(float64)-1500.5) > 0.001 {
		t.Fatalf("got %v, want 1500.5", total)
	}
}

func TestShapeResponseTruncatesLargePayloads(t *testing.T) {
	t.Parallel()

	big := make([]any, 0, 500)
	for i := range 500 {
		big = append(big, map[string]any{
			"sku":         strings.Repeat("x", 80),
			"index":       i,
			"monthly_usd": float64(i) * 1.5,
		})
	}
	shaped, err := ShapeResponse(map[string]any{"skus": big}, "")
	if err != nil {
		t.Fatalf("ShapeResponse failed: %v", err)
	}
	if shaped["truncated"] != true {
		t.Fatalf("expected truncated=true for large payload, got %v", shaped)
	}
	if shaped["schema"] == nil {
		t.Fatal("expected inferred schema on truncated response")
	}

	cropped, err := ShapeResponse(map[string]any{"skus": big}, "sum(data.skus.map(x, x.monthly_usd))")
	if err != nil {
		t.Fatalf("ShapeResponse cropped failed: %v", err)
	}
	if cropped["cropped"] != true {
		t.Fatalf("expected cropped=true, got %v", cropped)
	}
}

func TestEvalCELMixesWholeNumbersAndDecimals(t *testing.T) {
	data := map[string]any{"items": []any{map[string]any{"cost": 1.5}, map[string]any{"cost": 4.0}}}
	for expr, want := range map[string]any{
		"round2(1.5 + 0 + 2)":                         3.5,
		"round2(-47.73)":                              -47.73,
		"round2(7)":                                   7.0,
		"data.items[1].cost * 730":                    2920.0,
		"'v1 2' + string(size('ab') + 1)":             "v1 23",
		"data.items.filter(x, x.cost * 2 > 5).size()": int64(1),
	} {
		got, err := EvalCEL(t.Context(), expr, data)
		if err != nil || got != want {
			t.Errorf("%s = %v (%T), %v; want %v", expr, got, got, err, want)
		}
	}
	if _, err := EvalCEL(t.Context(), "1 + 'a'", nil); err == nil {
		t.Error("a type error must still be reported")
	}
}

func TestShortExpressionsCannotUseUpTheServer(t *testing.T) {
	numbers := make([]any, 60000)
	for i := range numbers {
		numbers[i] = 1.0
	}
	for name, expr := range map[string]string{
		"doubling": "[1]" + strings.Repeat(".map(a,[a,a])", 24),
		"nested":   "sum([1]" + strings.Repeat(".map(a,[a,a])", 24) + ")" + " + size(data.map(x, sum(data)))",
		"squared":  "data.map(x, sum(data))",
		"text":     "['" + strings.Repeat("x", 9000) + "']" + strings.Repeat(".map(a,[a,a])", 12),
		"long":     "1" + strings.Repeat("+1", maxExpression),
	} {
		start := time.Now()
		if _, err := EvalCEL(t.Context(), expr, numbers); err == nil {
			t.Errorf("%s must be stopped", name)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s ran for %s", name, took)
		}
	}
	if got, err := EvalCEL(t.Context(), "sum(data)", numbers); err != nil || got != 60000.0 {
		t.Errorf("one sum over the list: %v, %v", got, err)
	}
}
