package policy

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	// DefaultBQMaxBytesBilled caps a single BigQuery billing scan to 5 GiB by default.
	DefaultBQMaxBytesBilled int64 = 5 * 1024 * 1024 * 1024
)

var (
	ErrDeleteBlocked    = errors.New("DELETE operations are blocked in code; generate a Terraform or gcloud script instead")
	ErrMethodNotAllowed = errors.New("HTTP method is not allowed for this route")
	ErrHostNotAllowed   = errors.New("target host is not in the approved GCP API allowlist")
	ErrUnsafeURL        = errors.New("URL failed safety validation")
	ErrBQCapExceeded    = errors.New("BigQuery estimated bytes exceed MaximumBytesBilled policy cap")
	ErrSQLNotReadOnly   = errors.New("only read-only SELECT / WITH BigQuery queries are permitted")
)

// ApprovedGCPHosts enumerates the exact Google Cloud API hosts reachable by read/write tools.
var ApprovedGCPHosts = map[string]struct{}{
	"cloudbilling.googleapis.com":         {},
	"billingbudgets.googleapis.com":       {},
	"recommender.googleapis.com":          {},
	"cloudasset.googleapis.com":           {},
	"monitoring.googleapis.com":           {},
	"cloudresourcemanager.googleapis.com": {},
	"compute.googleapis.com":              {},
	"container.googleapis.com":            {},
	"run.googleapis.com":                  {},
	"storageinsights.googleapis.com":      {},
	"aiplatform.googleapis.com":           {},
	"bigquery.googleapis.com":             {},
}

// ValidateReadRequest enforces deterministic host-owned rules for read-only GCP API calls.
func ValidateReadRequest(method, rawURL string) (*url.URL, error) {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		m = http.MethodGet
	}
	if m == http.MethodDelete {
		return nil, ErrDeleteBlocked
	}
	if m != http.MethodGet {
		return nil, fmt.Errorf("%w: %s (only GET is allowed on read endpoints)", ErrMethodNotAllowed, m)
	}
	return validateApprovedURL(rawURL)
}

// ValidateApprovedWriteRequest validates a human-approved non-destructive write (PATCH/PUT/POST).
// DELETE is unconditionally blocked in code.
func ValidateApprovedWriteRequest(method, rawURL string) (*url.URL, error) {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == http.MethodDelete {
		return nil, ErrDeleteBlocked
	}
	switch m {
	case http.MethodPatch, http.MethodPut, http.MethodPost:
	default:
		return nil, fmt.Errorf("%w: %s", ErrMethodNotAllowed, m)
	}
	return validateApprovedURL(rawURL)
}

func validateApprovedURL(rawURL string) (*url.URL, error) {
	if strings.ContainsAny(rawURL, "\\\r\n\t") || strings.HasPrefix(rawURL, "//") {
		return nil, fmt.Errorf("%w: invalid characters or scheme-relative prefix", ErrUnsafeURL)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsafeURL, err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("%w: only https is allowed", ErrUnsafeURL)
	}
	if u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("%w: userinfo and fragments are forbidden", ErrUnsafeURL)
	}
	if u.Port() != "" {
		return nil, fmt.Errorf("%w: custom ports are forbidden", ErrUnsafeURL)
	}
	host := strings.ToLower(u.Hostname())
	if _, ok := ApprovedGCPHosts[host]; !ok {
		return nil, fmt.Errorf("%w: %s", ErrHostNotAllowed, host)
	}
	if hasTraversalSegment(u.EscapedPath()) {
		return nil, fmt.Errorf("%w: path traversal segment detected", ErrUnsafeURL)
	}
	return u, nil
}

func hasTraversalSegment(escapedPath string) bool {
	lower := strings.ToLower(escapedPath)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return true
	}
	for seg := range strings.SplitSeq(escapedPath, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

var sqlMutatingRe = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|MERGE|DROP|CREATE|ALTER|TRUNCATE|GRANT|REVOKE|CALL|EXECUTE|EXPORT|LOAD|BEGIN|COMMIT|ROLLBACK)\b`)

// ValidateReadOnlySQL rejects multi-statement or mutating BigQuery SQL before dry-run.
// It is a pre-check: callers must still require statementType SELECT from a dry run.
func ValidateReadOnlySQL(query string) error {
	code, err := sqlSkeleton(query)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSQLNotReadOnly, err)
	}
	code = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(code), ";"))
	if code == "" {
		return fmt.Errorf("%w: empty query", ErrSQLNotReadOnly)
	}
	if strings.Contains(code, ";") {
		return fmt.Errorf("%w: multiple statements are forbidden", ErrSQLNotReadOnly)
	}
	first := strings.ToUpper(strings.TrimLeft(code, "( \t\r\n"))
	if !strings.HasPrefix(first, "SELECT") && !strings.HasPrefix(first, "WITH") {
		return fmt.Errorf("%w: query must start with SELECT or WITH", ErrSQLNotReadOnly)
	}
	if sqlMutatingRe.MatchString(code) {
		return fmt.Errorf("%w: mutating SQL keyword detected", ErrSQLNotReadOnly)
	}
	return nil
}

// sqlSkeleton removes comments and blanks out string literals and quoted identifiers in a single
// left-to-right pass, so a comment marker inside a string cannot hide code, and the reverse.
func sqlSkeleton(q string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(q); {
		rest := q[i:]
		switch {
		case strings.HasPrefix(rest, "--"), rest[0] == '#':
			end := strings.IndexAny(rest, "\r\n")
			if end < 0 {
				return out.String(), nil
			}
			i += end
		case strings.HasPrefix(rest, "/*"):
			end := strings.Index(rest[2:], "*/")
			if end < 0 {
				return "", errors.New("unterminated comment")
			}
			out.WriteByte(' ')
			i += end + 4
		case rest[0] == '\'' || rest[0] == '"' || rest[0] == '`':
			delim := rest[:1]
			if triple := strings.Repeat(delim, 3); delim != "`" && strings.HasPrefix(rest, triple) {
				delim = triple
			}
			n := len(delim)
			for n < len(rest) && !strings.HasPrefix(rest[n:], delim) {
				if rest[n] == '\\' {
					n++
				}
				if len(delim) == 1 && n < len(rest) && (rest[n] == '\n' || rest[n] == '\r') {
					return "", errors.New("unterminated string or identifier")
				}
				n++
			}
			if n >= len(rest) {
				return "", errors.New("unterminated string or identifier")
			}
			out.WriteString(" _ ")
			i += n + len(delim)
		default:
			out.WriteByte(rest[0])
			i++
		}
	}
	return out.String(), nil
}

const bigQueryHost = "bigquery.googleapis.com"

var (
	bigQueryStartPath   = regexp.MustCompile(`^/bigquery/v2/projects/[^/]+/(jobs|queries)$`)
	bigQueryResultsPath = regexp.MustCompile(`^/bigquery/v2/projects/[^/]+/queries/[^/]+$`)
)

// ValidateBigQueryRequest allows only what a read-only query needs: starting a query job (POST) and
// reading its results (GET). Datasets, tables, uploads and job cancellation stay unreachable.
func ValidateBigQueryRequest(method, rawURL string) (*url.URL, error) {
	u, err := validateApprovedURL(rawURL)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(u.Hostname(), bigQueryHost) {
		return nil, fmt.Errorf("%w: %s", ErrHostNotAllowed, u.Hostname())
	}
	switch {
	case method == http.MethodDelete:
		return nil, ErrDeleteBlocked
	case method == http.MethodPost && bigQueryStartPath.MatchString(u.EscapedPath()):
	case method == http.MethodGet && bigQueryResultsPath.MatchString(u.EscapedPath()):
	default:
		return nil, fmt.Errorf("%w: %s %s", ErrMethodNotAllowed, method, u.EscapedPath())
	}
	return u, nil
}

// CheckBQBytesCap compares a dry-run byte estimate against the configured maximum.
func CheckBQBytesCap(estimatedBytes, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = DefaultBQMaxBytesBilled
	}
	if estimatedBytes > maxBytes {
		return fmt.Errorf("%w: estimated %d bytes > cap %d bytes", ErrBQCapExceeded, estimatedBytes, maxBytes)
	}
	return nil
}
