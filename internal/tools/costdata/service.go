// Package costdata feeds the deterministic analyzers from uploaded files or from a Cloud Billing
// BigQuery export, and reports where the numbers came from and how complete they are.
package costdata

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gcp-finops-agent/internal/finops"
	"gcp-finops-agent/internal/tools/bigquery"
	"gcp-finops-agent/internal/tools/uploads"
)

const (
	SourceUpload   = "upload"
	SourceBigQuery = "bigquery"

	maxListed = 25 // entries per list sent to the model

	defaultDays = 30
	maxDays     = 92

	AnomalyDescription    = "Find cost spikes on one day against a trailing baseline and the same weekday a week earlier. Read-only and deterministic. Works on a daily billing file or the configured Cloud Billing BigQuery export; each spike is reported once at its most specific scope, ranked by money, with data status and provenance."
	AllocationDescription = "Attribute spend to owners by label (team, env, cost-center, ...). Read-only and deterministic. Returns owners, an explicit unallocated bucket, unlabeled resources, label coverage and inconsistent label spellings, with data status and provenance."
)

// Service runs cost analyses. Export is nil unless a billing table is configured.
type Service struct {
	Uploads *uploads.Store
	Export  *Export
}

// NewExport builds the live source. Both the table and the paying project must be named explicitly;
// the active gcloud project is never used.
func NewExport(table, jobProject, location string, maxBytes int64) (*Export, error) {
	if table == "" && jobProject == "" {
		return nil, nil
	}
	if table == "" || jobProject == "" {
		return nil, errors.New("set both FINOPS_BILLING_TABLE and FINOPS_BQ_PROJECT to enable the BigQuery source")
	}
	if maxBytes <= 0 {
		return nil, errors.New("FINOPS_BQ_MAX_BYTES_BILLED must be a whole number of bytes above zero")
	}
	t, err := ParseTable(table)
	if err != nil {
		return nil, err
	}
	if !bigquery.ValidProjectID(jobProject) {
		return nil, fmt.Errorf("FINOPS_BQ_PROJECT %q is not a valid project ID", jobProject)
	}
	return &Export{Table: t, Client: &bigquery.Client{
		Project: jobProject, Location: location, MaxBytes: maxBytes, Token: bigquery.ADC(bigquery.Scope),
	}}, nil
}

// SourceInput selects the data. It is embedded in every analysis input.
type SourceInput struct {
	Source     string   `json:"source,omitempty" jsonschema:"'upload' for a file in this session or 'bigquery' for the configured Cloud Billing export. Default: upload when a file exists, otherwise bigquery"`
	FileID     string   `json:"file_id,omitempty" jsonschema:"Uploaded file ID; optional when the session has exactly one file"`
	CostColumn string   `json:"cost_column,omitempty" jsonschema:"Cost column of an uploaded file; default EffectiveCost, then BilledCost, net_cost, cost"`
	ProjectIDs []string `json:"project_ids,omitempty" jsonschema:"Only these Google Cloud project IDs"`
}

// Provenance tells the reader what the figures are based on.
type Provenance struct {
	Source         string   `json:"source"`
	Dataset        string   `json:"dataset"`
	CostBasis      string   `json:"cost_basis"`
	Currency       string   `json:"currency,omitempty"`
	PeriodStart    string   `json:"period_start,omitempty"`
	PeriodEnd      string   `json:"period_end,omitempty"`
	NewestDay      string   `json:"newest_day_in_data,omitempty"`
	Rows           int      `json:"rows"`
	EstimatedBytes int64    `json:"bigquery_estimated_bytes,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

type AnomalyInput struct {
	SourceInput
	Dimensions   []string `json:"dimensions,omitempty" jsonschema:"Scopes to check: resource, sku, project, service, region, label:<key>. Default resource, project, service"`
	Date         string   `json:"date,omitempty" jsonschema:"Day to evaluate as YYYY-MM-DD; default is the newest complete day"`
	BaselineDays int      `json:"baseline_days,omitempty" jsonschema:"Trailing baseline length, 7 to 90 days (default 28)"`
	MinDelta     float64  `json:"min_delta,omitempty" jsonschema:"Ignore changes below this amount in the billing currency (default 5)"`
}

type AnomalyOutput struct {
	finops.AnomalyResult
	Total     int        `json:"anomaly_count"`
	TotalGaps int        `json:"history_gap_count"`
	Data      Provenance `json:"data"`
}

type AllocationInput struct {
	SourceInput
	LabelKey string `json:"label_key,omitempty" jsonschema:"Label that names the owner, e.g. team, env, cost-center (default team)"`
	Days     int    `json:"days,omitempty" jsonschema:"BigQuery only: trailing days to include, 1 to 92 (default 30). Uploaded files are used in full"`
}

type AllocationOutput struct {
	Status finops.Status `json:"status"`
	finops.AllocationResult
	OwnerCount       int        `json:"owner_count"`
	UnallocatedCount int        `json:"unallocated_count"`
	UnlabeledCount   int        `json:"unlabeled_count"`
	Data             Provenance `json:"data"`
}

func (s *Service) Anomalies(ctx context.Context, sessionID string, in AnomalyInput) (*AnomalyOutput, error) {
	if in.BaselineDays == 0 {
		in.BaselineDays = 28
	}
	if in.BaselineDays < 7 || in.BaselineDays > 90 {
		return nil, errors.New("baseline_days must be between 7 and 90")
	}
	if in.MinDelta < 0 {
		return nil, errors.New("min_delta must not be negative")
	}
	opts := finops.AnomalyOptions{Dimensions: in.Dimensions, BaselineDays: in.BaselineDays, MinDelta: in.MinDelta}
	if len(opts.Dimensions) == 0 {
		opts.Dimensions = finops.DefaultAnomalyDimensions
	}
	if in.Date != "" {
		day, err := finops.ParseDay(in.Date)
		if err != nil {
			return nil, err
		}
		opts.Day = day
	}
	// Checked before a query is paid for.
	if _, err := finops.DetectAnomalies(nil, opts); err != nil {
		return nil, err
	}
	window := func(e *Export) (time.Time, time.Time, error) {
		last := e.lastCompleteDay()
		if opts.Day.IsZero() {
			opts.Day = last
		}
		return opts.Day.AddDate(0, 0, -in.BaselineDays), opts.Day, nil
	}
	// Service and project explain what changed inside a spike, whatever scopes are checked.
	fields := fieldsFor(append(slices.Clone(opts.Dimensions), "service", "project"))
	rows, data, err := s.load(ctx, sessionID, in.SourceInput, fields, window)
	if err != nil {
		return nil, err
	}
	if data.Source == SourceBigQuery && opts.Day.After(s.Export.lastCompleteDay()) {
		data.Warnings = append(data.Warnings, "the evaluated day is recent; its billing data may still be incomplete")
	}
	res, err := finops.DetectAnomalies(rows, opts)
	if err != nil {
		return nil, err
	}
	out := &AnomalyOutput{AnomalyResult: res, Total: len(res.Anomalies), TotalGaps: len(res.Gaps), Data: data}
	out.Anomalies, out.Gaps = head(res.Anomalies), head(res.Gaps)
	out.Status = degrade(out.Status, data)
	return out, nil
}

func (s *Service) Allocation(ctx context.Context, sessionID string, in AllocationInput) (*AllocationOutput, error) {
	if strings.TrimSpace(in.LabelKey) == "" {
		in.LabelKey = "team"
	}
	in.Days = cmp.Or(in.Days, defaultDays)
	if in.Days < 1 || in.Days > maxDays {
		return nil, fmt.Errorf("days must be between 1 and %d", maxDays)
	}
	fields := []string{"resource", "project", "service", "labels"}
	if s.Export != nil && !s.Export.Table.Detailed {
		fields = append(fields, "sku") // the standard export has nothing more specific
	}
	rows, data, err := s.load(ctx, sessionID, in.SourceInput, fields, func(e *Export) (time.Time, time.Time, error) {
		end := e.lastCompleteDay()
		return end.AddDate(0, 0, 1-in.Days), end, nil
	})
	if err != nil {
		return nil, err
	}
	res, err := finops.Allocate(rows, in.LabelKey)
	if err != nil {
		return nil, err
	}
	out := &AllocationOutput{
		Status: finops.StatusReady, AllocationResult: res, Data: data,
		OwnerCount: len(res.Owners), UnallocatedCount: len(res.TopUnallocated), UnlabeledCount: len(res.TopUnlabeled),
	}
	if len(rows) == 0 {
		out.Status = finops.StatusUnavailable
	}
	out.Owners, out.TopUnallocated, out.TopUnlabeled = head(res.Owners), head(res.TopUnallocated), head(res.TopUnlabeled)
	out.Inventory, out.Hygiene = head(res.Inventory), head(res.Hygiene)
	out.Status = degrade(out.Status, data)
	return out, nil
}

func (s *Service) load(ctx context.Context, sessionID string, in SourceInput, fields []string,
	window func(*Export) (time.Time, time.Time, error)) ([]finops.CostRow, Provenance, error) {
	source := strings.ToLower(strings.TrimSpace(in.Source))
	if source == "" {
		source = SourceUpload
		if in.FileID == "" && s.Export != nil && len(s.Uploads.List(sessionID)) == 0 {
			source = SourceBigQuery
		}
	}
	for _, p := range in.ProjectIDs {
		if source == SourceBigQuery && !bigquery.ValidProjectID(p) {
			return nil, Provenance{}, fmt.Errorf("invalid project ID %q", p)
		}
	}

	var rows []finops.CostRow
	data := Provenance{Source: source}
	switch source {
	case SourceUpload:
		ds, err := s.dataset(sessionID, in.FileID)
		if err != nil {
			return nil, data, err
		}
		up, err := fromDataset(ds, in.CostColumn, slices.Contains(fields, "labels"))
		if err != nil {
			return nil, data, err
		}
		rows = up.rows
		if len(in.ProjectIDs) > 0 {
			rows = slices.DeleteFunc(rows, func(r finops.CostRow) bool { return !slices.Contains(in.ProjectIDs, r.Project) })
		}
		data.Dataset, data.CostBasis = ds.Filename, up.costColumn
		if up.costColumn == "cost" {
			data.CostBasis = "cost plus nested credits, when present"
		}
		if up.skipped > 0 {
			data.Warnings = append(data.Warnings, fmt.Sprintf("%d of %d rows have no usable date or cost and were left out", up.skipped, ds.RowCount))
		}
	case SourceBigQuery:
		if s.Export == nil {
			return nil, data, errors.New("the BigQuery source is not configured; set FINOPS_BILLING_TABLE and FINOPS_BQ_PROJECT, or upload a billing file")
		}
		start, end, err := window(s.Export)
		if err != nil {
			return nil, data, err
		}
		loaded, res, err := s.Export.load(ctx, start, end, fields, in.ProjectIDs)
		if err != nil {
			return nil, data, err
		}
		rows = loaded
		data.Dataset, data.CostBasis = s.Export.Table.String(), "net cost (cost + credits)"
		data.EstimatedBytes = res.EstimatedBytes
		data.PeriodStart, data.PeriodEnd = start.Format(time.DateOnly), end.Format(time.DateOnly)
	default:
		return nil, data, fmt.Errorf("unknown source %q (use upload or bigquery)", in.Source)
	}

	currency, err := finops.SingleCurrency(rows)
	if err != nil {
		return nil, data, err
	}
	data.Currency, data.Rows = currency, len(rows)
	if len(rows) == 0 {
		data.Warnings = append(data.Warnings, "no cost rows matched; this is missing data, not zero cost")
		return rows, data, nil
	}
	oldest, newest := rows[0].Day, rows[0].Day
	for _, r := range rows {
		if r.Day.Before(oldest) {
			oldest = r.Day
		}
		if r.Day.After(newest) {
			newest = r.Day
		}
	}
	data.NewestDay = newest.Format(time.DateOnly)
	if source == SourceUpload {
		data.PeriodStart, data.PeriodEnd = oldest.Format(time.DateOnly), data.NewestDay
	} else if data.NewestDay < data.PeriodEnd {
		data.Warnings = append(data.Warnings, "the export has no rows after "+data.NewestDay+"; it may be delayed or stopped")
	} else if data.PeriodStart < oldest.Format(time.DateOnly) {
		data.Warnings = append(data.Warnings, "the export has no rows before "+oldest.Format(time.DateOnly))
	}
	return rows, data, nil
}

func (s *Service) dataset(sessionID, fileID string) (*uploads.Dataset, error) {
	if fileID != "" {
		ds, ok := s.Uploads.Get(sessionID, fileID)
		if !ok {
			return nil, fmt.Errorf("file %q not found in current session", fileID)
		}
		return ds, nil
	}
	files := s.Uploads.List(sessionID)
	switch len(files) {
	case 0:
		return nil, errors.New("no billing file is uploaded in this session")
	case 1:
		return files[0], nil
	}
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = f.ID + " (" + f.Filename + ")"
	}
	return nil, fmt.Errorf("several files are uploaded; pass file_id: %s", strings.Join(ids, ", "))
}

// degrade lowers ready to partial when the source itself had gaps.
func degrade(st finops.Status, data Provenance) finops.Status {
	if st == finops.StatusReady && len(data.Warnings) > 0 {
		return finops.StatusPartial
	}
	return st
}

func head[T any](s []T) []T {
	return s[:min(len(s), maxListed)]
}
