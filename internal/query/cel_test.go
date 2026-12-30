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
	nested := "[1]" + strings.Repeat(".map(a,[a,a])", 60)
	long := "[1,1]"
	for range 60 {
		long = "[" + long + "].map(x,x+x)[0]"
	}
	for name, expr := range map[string]string{
		"types":       "[1]" + strings.Repeat(".map(a,{a:a})", 40),
		"regex":       "'" + strings.Repeat("a", 5000) + "'.matches('(.{0,30}){33}(.{0,30}){33}b$')",
		"equal":       nested + " == " + nested,
		"not equal":   nested + " != " + nested,
		"in":          nested + " in [" + nested + "]",
		"many equal":  "data.map(x, data == data)",
		"long sum":    "sum(" + long + ")",
		"long avg":    "avg(" + long + ")",
		"long result": long,
		"list items":  "sum(data.map(x, data + data)) + sum(data.map(x, sum(data)))",
		"list as key": "{dyn(" + nested + "): 1}",
		"doubling":    "[1]" + strings.Repeat(".map(a,[a,a])", 24),
		"nested":      "sum([1]" + strings.Repeat(".map(a,[a,a])", 24) + ")" + " + size(data.map(x, sum(data)))",
		"squared":     "data.map(x, sum(data))",
		"text":        "['" + strings.Repeat("x", 9000) + "']" + strings.Repeat(".map(a,[a,a])", 12),
		"long":        "1" + strings.Repeat("+1", maxExpression),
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

func TestComparisonsKeepTheirMeaning(t *testing.T) {
	data := map[string]any{"names": []any{"a", "b"}, "tags": map[string]any{"team": "web"}, "n": 1.0}
	for expr, want := range map[string]bool{
		"data.names == ['a', 'b']":        true,
		"data.names != ['a', 'c']":        true,
		"data.tags == {'team': 'web'}":    true,
		"data.n == 1":                     true,
		"data.n != 1.0":                   false,
		"'a' in data.names":               true,
		"'web-1'.matches('^web-[0-9]+$')": true,
		"'z' in data.names":               false,
		"'team' in data.tags":             true,
		"'web' in data.tags":              false,
		"data.n in [1, 2]":                true,
	} {
		if got, err := EvalCEL(t.Context(), expr, data); err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", expr, got, err, want)
		}
	}
	if _, err := EvalCEL(t.Context(), "1 in dyn(2)", nil); err == nil {
		t.Error("in needs a list or a map")
	}
}
