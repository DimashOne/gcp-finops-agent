package costdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the billing day is a Pacific day, also in images without zoneinfo

	"gcp-finops-agent/internal/finops"
	"gcp-finops-agent/internal/tools/bigquery"
)

// maxExportRows bounds the grouped rows held in memory for one analysis.
const maxExportRows = 200_000

// Export reads one Cloud Billing BigQuery export table.
type Export struct {
	Table  Table
	Client *bigquery.Client
	Now    func() time.Time
}

// Table is a validated reference to a standard or detailed usage cost export.
type Table struct {
	Project, Dataset, Name string
	Detailed               bool // the detailed export adds resource names
	Managed                bool // written by Cloud Billing, so partitioned by ingestion time; false for a user's copy
}

var (
	datasetID   = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	exportTable = regexp.MustCompile(`^gcp_billing_export_(resource_)?v1_[A-Za-z0-9_-]{1,64}$`)
	managedName = regexp.MustCompile(`_v1_[0-9A-Fa-f]{6}(_[0-9A-Fa-f]{6}){2}$`)
	bigQueryJob = regexp.MustCompile(`^(//bigquery\.googleapis\.com/projects/[^/]+/jobs)/.+$`)
	pacific     = func() *time.Location {
		l, err := time.LoadLocation("America/Los_Angeles")
		if err != nil {
			panic(err) // tzdata is embedded
		}
		return l
	}()
)

// ParseTable accepts project.dataset.table and only Cloud Billing export table names.
func ParseTable(s string) (Table, error) {
	p := strings.Split(strings.Trim(strings.TrimSpace(s), "`"), ".")
	if len(p) != 3 {
		return Table{}, fmt.Errorf("billing table %q must look like project.dataset.gcp_billing_export_v1_XXXXXX", s)
	}
	if !bigquery.ValidProjectID(p[0]) || !datasetID.MatchString(p[1]) {
		return Table{}, fmt.Errorf("billing table %q has an invalid project or dataset", s)
	}
	m := exportTable.FindStringSubmatch(p[2])
	if m == nil {
		return Table{}, fmt.Errorf("table %q is not a standard or detailed usage cost export (gcp_billing_export_v1_* or gcp_billing_export_resource_v1_*)", p[2])
	}
	return Table{Project: p[0], Dataset: p[1], Name: p[2], Detailed: m[1] != "", Managed: managedName.MatchString(p[2])}, nil
}

func (t Table) String() string { return t.Project + "." + t.Dataset + "." + t.Name }

// exportFields maps row fields to fixed SQL. Nothing here comes from the model or the user.
var exportFields = map[string]string{
	// Every BigQuery job is a new resource that never recurs, so jobs are one scope per project.
	"resource": "REGEXP_REPLACE(COALESCE(resource.global_name, resource.name), r'" + bigQueryJob.String() + `', r'\1/*')`,
	"sku":      "sku.description",
	"project":  "project.id",
	"service":  "service.description",
	"region":   "location.region",
	"labels":   "TO_JSON_STRING(ARRAY(SELECT AS STRUCT key, value FROM UNNEST(labels) ORDER BY key, value))",
}

// load returns net cost per Pacific day for [start, end]. Credits are summed inside each cost row:
// joining UNNEST(credits) would repeat the cost of rows that carry several credits.
func (e *Export) load(ctx context.Context, start, end time.Time, fields, projects []string) ([]finops.CostRow, *bigquery.Result, error) {
	sel := []string{"CAST(DATE(usage_start_time, 'America/Los_Angeles') AS STRING) AS day", "currency", "cost_type"}
	groups := []string{"day", "currency", "cost_type"}
	for _, f := range fields {
		if f == "resource" && !e.Table.Detailed {
			continue
		}
		sel = append(sel, exportFields[f]+" AS f_"+f)
		groups = append(groups, "f_"+f)
	}
	params := []bigquery.Param{
		{Name: "start", Type: "DATE", Value: start.Format(time.DateOnly)},
		{Name: "end", Type: "DATE", Value: end.Format(time.DateOnly)},
	}
	where := `DATE(usage_start_time, 'America/Los_Angeles') BETWEEN @start AND @end
  AND usage_start_time >= TIMESTAMP(@start)` // prunes copies partitioned by usage time
	if e.Table.Managed {
		where += "\n  AND _PARTITIONTIME >= TIMESTAMP(@start)"
	}
	if len(projects) > 0 {
		where += "\n  AND project.id IN UNNEST(@projects)"
		params = append(params, bigquery.Param{Name: "projects", Type: "STRING", Array: true, Values: projects})
	}
	sql := fmt.Sprintf(`SELECT %s,
  SUM(cost) + SUM(IFNULL((SELECT SUM(c.amount) FROM UNNEST(credits) AS c), 0)) AS net_cost
FROM `+"`%s`"+`
WHERE %s
GROUP BY %s`, strings.Join(sel, ", "), e.Table, where, strings.Join(groups, ", "))

	client := *e.Client
	client.MaxRows = maxExportRows
	res, err := client.Query(ctx, sql, params)
	if errors.Is(err, bigquery.ErrTooManyRows) {
		return nil, nil, fmt.Errorf("%w; narrow it with project_ids or broader dimensions such as project and service", err)
	}
	if err != nil {
		return nil, nil, err
	}

	rows := make([]finops.CostRow, 0, len(res.Rows))
	labelSets := map[string]map[string]string{} // rows with equal labels share one read-only map
	for _, r := range res.Rows {
		day, err := finops.ParseDay(r["day"])
		if err != nil {
			return nil, nil, err
		}
		cost, err := strconv.ParseFloat(r["net_cost"], 64)
		if err != nil {
			return nil, nil, fmt.Errorf("billing export returned an invalid cost %q", r["net_cost"])
		}
		row := finops.CostRow{
			Day: day, Cost: cost, Currency: r["currency"], ChargeType: chargeType(r["cost_type"]),
			Resource: r["f_resource"], SKU: r["f_sku"], Project: r["f_project"], Service: r["f_service"], Region: r["f_region"],
		}
		if raw := r["f_labels"]; raw != "" {
			labels, ok := labelSets[raw]
			if !ok {
				var kv []struct{ Key, Value string }
				if err := json.Unmarshal([]byte(raw), &kv); err != nil {
					return nil, nil, fmt.Errorf("decode labels: %w", err)
				}
				labels = make(map[string]string, len(kv))
				for _, l := range kv {
					labels[l.Key] = l.Value
				}
				labelSets[raw] = labels
			}
			row.Labels = labels
		}
		rows = append(rows, row)
	}
	return rows, res, nil
}

// lastCompleteDay is two Pacific days back: cost details usually arrive within a day, sometimes later.
func (e *Export) lastCompleteDay() time.Time {
	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	y, m, d := now().In(pacific).Date()
	return time.Date(y, m, d-2, 0, 0, 0, 0, time.UTC)
}

// chargeType maps export cost_type and FOCUS ChargeCategory values to one vocabulary.
func chargeType(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "regular" {
		return "usage"
	}
	return s
}

// fieldsFor lists the row fields a set of analysis dimensions needs.
func fieldsFor(dimensions []string) []string {
	var out []string
	for _, d := range dimensions {
		if strings.HasPrefix(d, "label:") {
			d = "labels"
		}
		if _, ok := exportFields[d]; ok && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}
