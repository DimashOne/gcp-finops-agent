// Package bigquery is a minimal read-only BigQuery REST client. Every query is dry-run first, must
// be a SELECT, must fit the byte cap, and then runs with maximumBytesBilled set to the same cap.
package bigquery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"cloud.google.com/go/auth/credentials"

	"gcp-finops-agent/internal/policy"
)

const (
	baseURL = "https://bigquery.googleapis.com/bigquery/v2/projects/"
	// jobs.insert, used for the dry run, does not accept bigquery.readonly. Read-only access comes from
	// the IAM roles, the fixed query templates, the statement type check and the URL policy.
	Scope = "https://www.googleapis.com/auth/bigquery"
	// maxResponseBytes bounds one HTTP response; BigQuery pages are about 10 MB or less.
	maxResponseBytes = 32 << 20
	pageRows         = 10000
	queryTimeout     = 3 * time.Minute
)

// ErrTooManyRows means the result exceeds the row cap. A cut-off result would give wrong totals.
var ErrTooManyRows = errors.New("query result exceeds the row cap")

type TokenSource func(ctx context.Context) (string, error)

// ADC reads Application Default Credentials on first use, so startup never touches them.
func ADC(scope string) TokenSource {
	load := sync.OnceValues(func() (TokenSource, error) {
		creds, err := credentials.DetectDefault(&credentials.DetectOptions{Scopes: []string{scope}})
		if err != nil {
			return nil, fmt.Errorf("find Application Default Credentials: %w", err)
		}
		return func(ctx context.Context) (string, error) {
			t, err := creds.Token(ctx)
			if err != nil {
				return "", fmt.Errorf("get access token: %w", err)
			}
			return t.Value, nil
		}, nil
	})
	return func(ctx context.Context) (string, error) {
		src, err := load()
		if err != nil {
			return "", err
		}
		return src(ctx)
	}
}

// Client runs queries billed to one explicitly configured project.
type Client struct {
	Project  string // project that runs and pays for the query jobs
	Location string // optional; BigQuery infers it from the tables
	MaxBytes int64
	MaxRows  int
	Token    TokenSource
	// Transport is replaced in tests. The URL policy applies to every transport.
	Transport http.RoundTripper
	// PollWait bounds one server-side wait for an unfinished job.
	PollWait time.Duration
}

var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func ValidProjectID(s string) bool { return projectID.MatchString(s) }

type Param struct {
	Name, Type string // Type is STRING, DATE or TIMESTAMP
	Value      string
	Values     []string // set for ARRAY<Type>
	Array      bool
}

// Result holds rows keyed by column name. NULL cells are absent.
type Result struct {
	Rows           []map[string]string
	EstimatedBytes int64
	JobID          string
}

type apiType struct {
	Type      string   `json:"type"`
	ArrayType *apiType `json:"arrayType,omitempty"`
}

type apiValue struct {
	Value       *string    `json:"value,omitempty"`
	ArrayValues []apiValue `json:"arrayValues,omitempty"`
}

type apiParam struct {
	Name  string   `json:"name"`
	Type  apiType  `json:"parameterType"`
	Value apiValue `json:"parameterValue"`
}

func toAPI(params []Param) []apiParam {
	out := make([]apiParam, 0, len(params))
	for _, p := range params {
		ap := apiParam{Name: p.Name, Type: apiType{Type: p.Type}}
		if p.Array {
			ap.Type = apiType{Type: "ARRAY", ArrayType: &apiType{Type: p.Type}}
			ap.Value.ArrayValues = []apiValue{}
			for i := range p.Values {
				ap.Value.ArrayValues = append(ap.Value.ArrayValues, apiValue{Value: &p.Values[i]})
			}
		} else {
			v := p.Value
			ap.Value.Value = &v
		}
		out = append(out, ap)
	}
	return out
}

type queryResponse struct {
	JobComplete  bool `json:"jobComplete"`
	JobReference struct {
		JobID    string `json:"jobId"`
		Location string `json:"location"`
	} `json:"jobReference"`
	TotalRows string `json:"totalRows"`
	PageToken string `json:"pageToken"`
	Schema    struct {
		Fields []struct {
			Name string `json:"name"`
		} `json:"fields"`
	} `json:"schema"`
	Rows []struct {
		F []struct {
			V *string `json:"v"` // templates return scalars only
		} `json:"f"`
	} `json:"rows"`
}

func (c *Client) Query(ctx context.Context, sql string, params []Param) (*Result, error) {
	if !ValidProjectID(c.Project) {
		return nil, fmt.Errorf("invalid BigQuery job project %q", c.Project)
	}
	if err := policy.ValidateReadOnlySQL(sql); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	maxBytes := c.MaxBytes
	if maxBytes <= 0 {
		maxBytes = policy.DefaultBQMaxBytesBilled
	}
	estimated, err := c.dryRun(ctx, sql, params)
	if err != nil {
		return nil, fmt.Errorf("dry run: %w", err)
	}
	if err := policy.CheckBQBytesCap(estimated, maxBytes); err != nil {
		return nil, err
	}

	wait := c.PollWait
	if wait <= 0 {
		wait = 20 * time.Second
	}
	body := map[string]any{
		"query": sql, "useLegacySql": false, "maximumBytesBilled": strconv.FormatInt(maxBytes, 10),
		"parameterMode": "NAMED", "queryParameters": toAPI(params),
		"timeoutMs": wait.Milliseconds(), "maxResults": pageRows,
	}
	if c.Location != "" {
		body["location"] = c.Location
	}
	var page queryResponse
	if err := c.do(ctx, http.MethodPost, baseURL+c.Project+"/queries", body, &page); err != nil {
		return nil, err
	}
	res := &Result{EstimatedBytes: estimated, JobID: page.JobReference.JobID}
	ref := page.JobReference

	for {
		if page.JobComplete {
			if n, _ := strconv.Atoi(page.TotalRows); c.MaxRows > 0 && n > c.MaxRows {
				return nil, fmt.Errorf("%w: %d rows > %d", ErrTooManyRows, n, c.MaxRows)
			}
			for _, r := range page.Rows {
				if len(r.F) != len(page.Schema.Fields) {
					return nil, errors.New("BigQuery returned a row that does not match its schema")
				}
				row := make(map[string]string, len(r.F))
				for i, cell := range r.F {
					if cell.V != nil {
						row[page.Schema.Fields[i].Name] = *cell.V
					}
				}
				res.Rows = append(res.Rows, row)
			}
			if page.PageToken == "" {
				return res, nil
			}
		}
		if ref.JobID == "" {
			return nil, errors.New("BigQuery returned no job ID for an unfinished query")
		}
		q := url.Values{"maxResults": {strconv.Itoa(pageRows)}, "timeoutMs": {strconv.FormatInt(wait.Milliseconds(), 10)}}
		if ref.Location != "" {
			q.Set("location", ref.Location)
		}
		if page.PageToken != "" {
			q.Set("pageToken", page.PageToken)
		}
		page = queryResponse{}
		if err := c.do(ctx, http.MethodGet, baseURL+c.Project+"/queries/"+url.PathEscape(ref.JobID)+"?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
	}
}

// dryRun uses jobs.insert because only a Job reports the statement type.
func (c *Client) dryRun(ctx context.Context, sql string, params []Param) (int64, error) {
	body := map[string]any{"configuration": map[string]any{
		"dryRun": true,
		"query":  map[string]any{"query": sql, "useLegacySql": false, "parameterMode": "NAMED", "queryParameters": toAPI(params)},
	}}
	if c.Location != "" {
		body["jobReference"] = map[string]any{"projectId": c.Project, "location": c.Location}
	}
	var job struct {
		Statistics struct {
			Query struct {
				StatementType       string `json:"statementType"`
				TotalBytesProcessed string `json:"totalBytesProcessed"`
			} `json:"query"`
		} `json:"statistics"`
	}
	if err := c.do(ctx, http.MethodPost, baseURL+c.Project+"/jobs", body, &job); err != nil {
		return 0, err
	}
	if st := job.Statistics.Query.StatementType; st != "SELECT" {
		return 0, fmt.Errorf("%w: BigQuery reports statement type %q", policy.ErrSQLNotReadOnly, st)
	}
	n, err := strconv.ParseInt(job.Statistics.Query.TotalBytesProcessed, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("BigQuery returned no byte estimate; refusing to run the query")
	}
	return n, nil
}

func (c *Client) do(ctx context.Context, method, rawURL string, in, out any) error {
	u, err := policy.ValidateBigQueryRequest(method, rawURL)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	if c.Token == nil {
		return errors.New("no BigQuery credentials configured")
	}
	token, err := c.Token(ctx)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	httpClient := &http.Client{
		Transport: c.Transport,
		Timeout:   60 * time.Second,
		// A redirect would leave the validated URL, so it is an error.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("BigQuery request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read BigQuery response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return errors.New("BigQuery response is too large")
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error.Message == "" {
			e.Error.Message = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("BigQuery HTTP %d: %s", resp.StatusCode, e.Error.Message)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode BigQuery response: %w", err)
	}
	return nil
}
