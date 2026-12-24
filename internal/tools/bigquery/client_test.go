package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"gcp-finops-agent/internal/policy"
)

type fake struct {
	t         *testing.T
	statement string
	bytes     string
	responses []string // replies to queries and getQueryResults, in order
	status    int
	calls     []string
	bodies    []map[string]any
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
		f.t.Errorf("Authorization = %q", got)
	}
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	body := map[string]any{}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	f.bodies = append(f.bodies, body)
	reply := func(code int, s string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Location": {"https://evil.example/"}}, Body: io.NopCloser(strings.NewReader(s)), Request: r}, nil
	}
	if f.status != 0 {
		return reply(f.status, `{"error":{"message":"Access Denied"}}`)
	}
	if strings.HasSuffix(r.URL.Path, "/jobs") {
		return reply(200, `{"statistics":{"query":{"statementType":"`+f.statement+`","totalBytesProcessed":"`+f.bytes+`"}}}`)
	}
	next := f.responses[0]
	f.responses = f.responses[1:]
	return reply(200, next)
}

func newFake(t *testing.T, responses ...string) (*fake, *Client) {
	f := &fake{t: t, statement: "SELECT", bytes: "1000", responses: responses}
	return f, &Client{Project: "acme-finops", MaxBytes: 5000, MaxRows: 10, Transport: f,
		Token: func(context.Context) (string, error) { return "test-token", nil }}
}

func TestQueryWaitsPagesAndCaps(t *testing.T) {
	const schema = `"schema":{"fields":[{"name":"a"},{"name":"b"}]},"totalRows":"2"`
	f, c := newFake(t,
		`{"jobComplete":false,"jobReference":{"jobId":"j1","location":"EU"}}`,
		`{"jobComplete":true,"jobReference":{"jobId":"j1","location":"EU"},`+schema+`,"pageToken":"p2","rows":[{"f":[{"v":"1"},{"v":null}]}]}`,
		`{"jobComplete":true,"jobReference":{"jobId":"j1","location":"EU"},`+schema+`,"rows":[{"f":[{"v":"2"},{"v":"x"}]}]}`)
	res, err := c.Query(context.Background(), "SELECT a, b FROM t WHERE p IN UNNEST(@p)", []Param{{Name: "p", Type: "STRING", Array: true, Values: []string{"x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 || res.Rows[1]["b"] != "x" || res.EstimatedBytes != 1000 {
		t.Fatalf("got %+v", res)
	}
	if _, isSet := res.Rows[0]["b"]; isSet {
		t.Fatal("NULL must be absent, not empty")
	}
	want := "POST /bigquery/v2/projects/acme-finops/jobs,POST /bigquery/v2/projects/acme-finops/queries," +
		"GET /bigquery/v2/projects/acme-finops/queries/j1,GET /bigquery/v2/projects/acme-finops/queries/j1"
	if got := strings.Join(f.calls, ","); got != want {
		t.Fatalf("calls:\n%s\nwant:\n%s", got, want)
	}
	if f.bodies[1]["maximumBytesBilled"] != "5000" || f.bodies[1]["useLegacySql"] != false {
		t.Fatalf("query body %v", f.bodies[1])
	}
}

func TestQueryStopsBeforeRunning(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		change func(*fake, *Client)
		sql    string
		want   error
		calls  int
	}{
		"over the byte cap":  {func(f *fake, _ *Client) { f.bytes = "5001" }, "SELECT 1", policy.ErrBQCapExceeded, 1},
		"server says script": {func(f *fake, _ *Client) { f.statement = "SCRIPT" }, "SELECT 1", policy.ErrSQLNotReadOnly, 1},
		"no byte estimate":   {func(f *fake, _ *Client) { f.bytes = "" }, "SELECT 1", nil, 1},
		"mutating SQL":       {func(*fake, *Client) {}, "DROP TABLE t", policy.ErrSQLNotReadOnly, 0},
		"access denied":      {func(f *fake, _ *Client) { f.status = 403 }, "SELECT 1", nil, 1},
		"redirect":           {func(f *fake, _ *Client) { f.status = 302 }, "SELECT 1", nil, 1},
		"bad project":        {func(_ *fake, c *Client) { c.Project = "a/../b" }, "SELECT 1", nil, 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, c := newFake(t)
			tc.change(f, c)
			_, err := c.Query(ctx, tc.sql, nil)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(f.calls) != tc.calls {
				t.Fatalf("calls %v, want %d", f.calls, tc.calls)
			}
		})
	}
}

func TestTooManyRowsIsAnError(t *testing.T) {
	_, c := newFake(t, `{"jobComplete":true,"totalRows":"11","schema":{"fields":[]}}`)
	if _, err := c.Query(context.Background(), "SELECT 1", nil); !errors.Is(err, ErrTooManyRows) {
		t.Fatalf("err = %v", err)
	}
}
