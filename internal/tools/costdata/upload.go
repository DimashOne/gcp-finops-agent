package costdata

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gcp-finops-agent/internal/finops"
	"gcp-finops-agent/internal/tools/uploads"
)

// Column names by field, in order of preference. They cover FOCUS files and JSON, CSV or Parquet
// dumps of the standard and detailed exports; dotted names also reach into nested objects.
var (
	dayColumns      = []string{"ChargePeriodStart", "usage_start_time", "usage_date", "date", "day"}
	costColumns     = []string{"EffectiveCost", "BilledCost", "net_cost", "cost"}
	currencyColumns = []string{"BillingCurrency", "currency"}
	projectColumns  = []string{"SubAccountId", "SubAccountName", "project.id", "project_id", "project"}
	serviceColumns  = []string{"ServiceName", "service.description", "service_description", "service"}
	skuColumns      = []string{"sku.description", "sku_description", "x_SkuDescription", "SkuId", "sku"}
	regionColumns   = []string{"RegionName", "RegionId", "location.region", "region"}
	resourceColumns = []string{"ResourceName", "ResourceId", "resource.global_name", "resource.name", "resource_name"}
	chargeColumns   = []string{"ChargeCategory", "cost_type"}
	labelColumns    = []string{"Tags", "x_Tags", "labels"}
	labelPrefixes   = []string{"labels.", "label_", "tag_", "Tag"}
)

func field(row map[string]any, name string) any {
	if v, ok := row[name]; ok {
		return v
	}
	head, rest, nested := strings.Cut(name, ".")
	if m, ok := row[head].(map[string]any); nested && ok {
		return field(m, rest)
	}
	return nil
}

func text(row map[string]any, names []string) string {
	for _, n := range names {
		if s := scalarText(field(row, n)); s != "" {
			return s
		}
	}
	return ""
}

func scalarText(v any) string {
	switch v := v.(type) {
	case nil, map[string]any, []any:
		return ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64) // numeric IDs must not turn into 1e+11
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func number(v any) (float64, bool) {
	f, ok := uploads.Number(v)
	return f, ok && f-f == 0 // rejects NaN and infinities
}

func rowDay(row map[string]any) (time.Time, bool) {
	for _, n := range dayColumns {
		switch v := field(row, n).(type) {
		case time.Time:
			return v.UTC().Truncate(24 * time.Hour), true
		case string:
			if d, err := finops.ParseDay(v); err == nil {
				return d, true
			}
		}
	}
	return time.Time{}, false
}

// credits sums the nested credits of a native export row. Such rows store cost before credits.
func credits(row map[string]any) float64 {
	list, _ := row["credits"].([]any)
	var sum float64
	for _, c := range list {
		if m, ok := c.(map[string]any); ok {
			if v, ok := number(m["amount"]); ok {
				sum += v
			}
		}
	}
	return sum
}

type labelColumn struct{ name, key string }

// flatLabelColumns finds columns that hold one label each, such as labels.team or tag_env.
func flatLabelColumns(columns []string) []labelColumn {
	var out []labelColumn
	for _, col := range slices.Sorted(slices.Values(columns)) {
		for _, p := range labelPrefixes {
			if k, ok := strings.CutPrefix(col, p); ok && k != "" && !slices.Contains(labelColumns, col) {
				out = append(out, labelColumn{col, strings.ToLower(k)})
				break
			}
		}
	}
	return out
}

func rowLabels(row map[string]any, flat []labelColumn) map[string]string {
	out := map[string]string{}
	set := func(k string, v any) {
		if s := scalarText(v); strings.TrimSpace(k) != "" && s != "" {
			out[k] = s
		}
	}
	for _, col := range labelColumns {
		v := row[col]
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			var decoded any
			if json.Unmarshal([]byte(s), &decoded) == nil {
				v = decoded
			}
		}
		switch v := v.(type) {
		case map[string]any:
			for k, val := range v {
				set(k, val)
			}
		case []any: // [{key, value}] in the export, [{Key, Value}] in FOCUS x_Tags
			for _, item := range v {
				if m, ok := item.(map[string]any); ok {
					set(text(m, []string{"key", "Key"}), firstPresent(m, "value", "Value"))
				}
			}
		}
	}
	for _, c := range flat {
		set(c.key, row[c.name])
	}
	// The demo files and some spreadsheets write a placeholder instead of leaving the cell empty.
	for k, v := range out {
		if strings.EqualFold(v, "untagged") || strings.EqualFold(v, "unlabeled") {
			delete(out, k)
		}
	}
	return out
}

func firstPresent(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v
		}
	}
	return nil
}

type uploadRows struct {
	rows       []finops.CostRow
	skipped    int
	costColumn string
}

// fromDataset normalizes an uploaded file. Rows without a usable day or cost are counted, not guessed.
func fromDataset(ds *uploads.Dataset, costColumn string) (uploadRows, error) {
	out := uploadRows{costColumn: strings.TrimSpace(costColumn)}
	hasCost := func(name string) bool {
		for _, r := range ds.Rows {
			if _, ok := number(field(r, name)); ok {
				return true
			}
		}
		return false
	}
	if out.costColumn == "" {
		if i := slices.IndexFunc(costColumns, hasCost); i >= 0 {
			out.costColumn = costColumns[i]
		}
	} else if !hasCost(out.costColumn) {
		return out, fmt.Errorf("column %q in %s has no numeric values", out.costColumn, ds.Filename)
	}
	if out.costColumn == "" {
		return out, fmt.Errorf("%s has no recognized cost column (%s); pass cost_column", ds.Filename, strings.Join(costColumns, ", "))
	}
	flat := flatLabelColumns(ds.Columns)
	for _, r := range ds.Rows {
		cost, okCost := number(field(r, out.costColumn))
		day, okDay := rowDay(r)
		if !okCost || !okDay {
			out.skipped++
			continue
		}
		if out.costColumn == "cost" {
			cost += credits(r)
		}
		out.rows = append(out.rows, finops.CostRow{
			Day: day, Cost: cost, Currency: text(r, currencyColumns), Project: text(r, projectColumns),
			Service: text(r, serviceColumns), SKU: text(r, skuColumns), Region: text(r, regionColumns),
			Resource: bigQueryJob.ReplaceAllString(text(r, resourceColumns), "$1/*"), ChargeType: chargeType(text(r, chargeColumns)), Labels: rowLabels(r, flat),
		})
	}
	if len(out.rows) == 0 {
		return out, fmt.Errorf("%s has no row with both a cost and a YYYY-MM-DD date in one of: %s", ds.Filename, strings.Join(dayColumns, ", "))
	}
	return out, nil
}
