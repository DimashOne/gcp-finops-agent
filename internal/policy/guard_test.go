package policy

import (
	"errors"
	"testing"
)

func TestValidateReadRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		method  string
		url     string
		wantErr error
	}{
		{
			name:   "valid billing catalog GET",
			method: "GET",
			url:    "https://cloudbilling.googleapis.com/v1/services",
		},
		{
			name:    "DELETE is always blocked",
			method:  "DELETE",
			url:     "https://compute.googleapis.com/compute/v1/projects/p/zones/z/instances/vm1",
			wantErr: ErrDeleteBlocked,
		},
		{
			name:    "PATCH blocked on read path",
			method:  "PATCH",
			url:     "https://billingbudgets.googleapis.com/v1/billingAccounts/1/budgets/2",
			wantErr: ErrMethodNotAllowed,
		},
		{
			name:    "unapproved host blocked",
			method:  "GET",
			url:     "https://metadata.google.internal/computeMetadata/v1/",
			wantErr: ErrHostNotAllowed,
		},
		{
			name:    "plain http blocked",
			method:  "GET",
			url:     "http://cloudbilling.googleapis.com/v1/services",
			wantErr: ErrUnsafeURL,
		},
		{
			name:    "path traversal blocked",
			method:  "GET",
			url:     "https://cloudbilling.googleapis.com/v1/services/../admin",
			wantErr: ErrUnsafeURL,
		},
		{
			name:    "encoded traversal blocked",
			method:  "GET",
			url:     "https://cloudbilling.googleapis.com/v1/%2e%2e/admin",
			wantErr: ErrUnsafeURL,
		},
		{
			name:    "custom port blocked",
			method:  "GET",
			url:     "https://cloudbilling.googleapis.com:8443/v1/services",
			wantErr: ErrUnsafeURL,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ValidateReadRequest(tc.method, tc.url)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got error %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateApprovedWriteRequestBlocksDelete(t *testing.T) {
	t.Parallel()

	if _, err := ValidateApprovedWriteRequest("DELETE", "https://billingbudgets.googleapis.com/v1/x"); !errors.Is(err, ErrDeleteBlocked) {
		t.Fatalf("expected ErrDeleteBlocked, got %v", err)
	}
	if _, err := ValidateApprovedWriteRequest("PATCH", "https://billingbudgets.googleapis.com/v1/billingAccounts/1/budgets/b1"); err != nil {
		t.Fatalf("expected valid PATCH to pass, got %v", err)
	}
}

func TestValidateReadOnlySQL(t *testing.T) {
	t.Parallel()

	valid := []string{
		"SELECT service.description, SUM(cost) FROM `proj.billing.gcp_billing_export` GROUP BY 1",
		"WITH totals AS (SELECT cost FROM t) SELECT SUM(cost) FROM totals;",
		"SELECT cost FROM `acme-billing-export.load.create`",
		"SELECT 'drop; -- it''s' AS note, \"/* delete */\" -- update\nFROM t # merge",
		`SELECT r'\'', """a "quoted" ; b""", 'it\'s; fine' FROM t`,
		"(SELECT 1) UNION ALL (SELECT 2)",
	}
	for _, q := range valid {
		if err := ValidateReadOnlySQL(q); err != nil {
			t.Errorf("expected valid SQL %q, got %v", q, err)
		}
	}

	invalid := []string{
		"DELETE FROM billing WHERE 1=1",
		"SELECT 1; DROP TABLE billing",
		"WITH x AS (SELECT 1) UPDATE t SET a=1",
		"EXPORT DATA OPTIONS(uri='gs://bucket/*') AS SELECT * FROM billing",
		"SELECT '/*'; DROP TABLE d.t; SELECT '*/'",
		"SELECT '--'; DROP TABLE d.t",
		"SELECT '#'; DROP TABLE d.t",
		"SELECT `/*`; DROP TABLE d.t; SELECT `*/`",
		`SELECT '\\'; DROP TABLE d.t; SELECT ''`,
		"SELECT '''a'b'''; DROP TABLE d.t",
		"SELECT 'open",
		"SELECT 1 /* open",
		"-- only a comment",
	}
	for _, q := range invalid {
		if err := ValidateReadOnlySQL(q); !errors.Is(err, ErrSQLNotReadOnly) {
			t.Errorf("expected ErrSQLNotReadOnly for %q, got %v", q, err)
		}
	}
}

func TestCheckBQBytesCap(t *testing.T) {
	t.Parallel()

	if err := CheckBQBytesCap(1000, 2000); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := CheckBQBytesCap(3000, 2000); !errors.Is(err, ErrBQCapExceeded) {
		t.Fatalf("expected ErrBQCapExceeded, got %v", err)
	}
}

func TestValidateBigQueryRequest(t *testing.T) {
	t.Parallel()

	const base = "https://bigquery.googleapis.com/bigquery/v2/projects/acme-finops"
	for _, r := range [][2]string{{"POST", base + "/jobs"}, {"POST", base + "/queries"}, {"GET", base + "/queries/job_1?pageToken=x"}} {
		if _, err := ValidateBigQueryRequest(r[0], r[1]); err != nil {
			t.Errorf("%s %s: %v", r[0], r[1], err)
		}
	}
	for _, r := range [][2]string{
		{"DELETE", base + "/jobs/job_1/delete"},
		{"POST", base + "/jobs/job_1/cancel"},
		{"POST", base + "/datasets"},
		{"PATCH", base + "/datasets/d/tables/t"},
		{"GET", base + "/datasets"},
		{"POST", "https://compute.googleapis.com/bigquery/v2/projects/p/jobs"},
		{"POST", "https://bigquery.googleapis.com.evil.example/bigquery/v2/projects/p/jobs"},
	} {
		if _, err := ValidateBigQueryRequest(r[0], r[1]); err == nil {
			t.Errorf("%s %s must be rejected", r[0], r[1])
		}
	}
}
