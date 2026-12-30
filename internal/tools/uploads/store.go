package uploads

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/xuri/excelize/v2"

	"gcp-finops-agent/internal/finops"
)

const MaxUploadBytes = 25 << 20

type Dataset struct {
	ID         string           `json:"id"`
	SessionID  string           `json:"session_id"`
	Filename   string           `json:"filename"`
	Format     string           `json:"format"`
	Columns    []string         `json:"columns"`
	Rows       []map[string]any `json:"-"`
	RowCount   int              `json:"row_count"`
	UploadedAt time.Time        `json:"uploaded_at"`

	owner  string
	memory int
}

// Store keeps uploaded datasets in memory, strictly isolated per session.
type Store struct {
	parsing  sync.Mutex // one file at a time: a table under construction is not in the total yet
	mu       sync.RWMutex
	datasets map[string]*Dataset
}

func NewStore() *Store {
	return &Store{datasets: make(map[string]*Dataset)}
}

// Add stores a file for a session that is its own owner.
func (s *Store) Add(sessionID, filename string, data []byte) (*Dataset, error) {
	return s.AddFor(sessionID, sessionID, filename, data)
}

// AddFor stores a file for a session. The memory of all sessions of one owner counts together.
func (s *Store) AddFor(owner, sessionID, filename string, data []byte) (*Dataset, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("uploaded file %q is empty", filename)
	}
	if len(data) > MaxUploadBytes {
		return nil, fmt.Errorf("file exceeds %d MiB limit", MaxUploadBytes/(1024*1024))
	}

	filename = shorten(filepath.Base(filename), maxName)
	ext := strings.ToLower(filepath.Ext(filename))
	s.parsing.Lock()
	defer s.parsing.Unlock()
	cols, rows, err := parse(ext, data)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", filename, err)
	}
	rows.memory += valueMemory(cols) + fileMemory

	ds := &Dataset{
		ID:         "file_" + uuid.NewV4().String()[:8],
		SessionID:  sessionID,
		Filename:   filename,
		Format:     strings.TrimPrefix(ext, "."),
		Columns:    cols,
		Rows:       rows.rows,
		RowCount:   len(rows.rows),
		owner:      owner,
		memory:     rows.memory,
		UploadedAt: time.Now().UTC(),
	}

	s.mu.Lock()
	s.makeRoom(owner, ds.memory)
	s.datasets[ds.ID] = ds
	s.mu.Unlock()
	return ds, nil
}

func parse(ext string, data []byte) (cols []string, rows table, err error) {
	// A damaged file can make a format library panic.
	defer func() {
		if recover() != nil {
			err = errors.New("the file is damaged")
		}
	}()
	switch ext {
	case ".csv":
		return parseDelimited(data, ',')
	case ".tsv":
		return parseDelimited(data, '\t')
	case ".json", ".jsonl", ".ndjson":
		return parseJSON(data)
	case ".xlsx":
		return parseXLSX(data)
	case ".parquet":
		return parseParquet(data)
	}
	return nil, rows, fmt.Errorf("unsupported file format %q (supported: .csv, .tsv, .json, .jsonl, .xlsx, .parquet)", ext)
}

func (s *Store) List(sessionID string) []*Dataset {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*Dataset
	for _, ds := range s.datasets {
		if ds.SessionID == sessionID {
			out = append(out, ds)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UploadedAt.Before(out[j].UploadedAt) })
	return out
}

// Get returns a dataset only if it belongs to sessionID.
func (s *Store) Get(sessionID, fileID string) (*Dataset, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ds, ok := s.datasets[fileID]
	if !ok || ds.SessionID != sessionID {
		return nil, false
	}
	return ds, true
}

type Filter struct {
	Column string `json:"column" jsonschema:"Column name"`
	Op     string `json:"op" jsonschema:"Operator: eq, neq, contains, gt, gte, lt, lte"`
	Value  string `json:"value" jsonschema:"Comparison value"`
}

type Aggregation struct {
	Column string `json:"column" jsonschema:"Numeric column name (ignored for count)"`
	Op     string `json:"op" jsonschema:"Aggregation: sum, avg, min, max, count"`
	Alias  string `json:"alias,omitempty" jsonschema:"Optional output column name"`
}

type QueryInput struct {
	FileID       string        `json:"file_id" jsonschema:"Dataset ID from uploaded files, e.g. file_12345678"`
	Mode         string        `json:"mode,omitempty" jsonschema:"'schema' to inspect columns and sample rows, or 'query' (default) to filter/group/aggregate"`
	Filters      []Filter      `json:"filters,omitempty" jsonschema:"Optional row filters applied before grouping"`
	GroupBy      []string      `json:"group_by,omitempty" jsonschema:"Optional column names to group by"`
	Aggregations []Aggregation `json:"aggregations,omitempty" jsonschema:"Aggregations to compute when grouping or summarizing"`
	SortBy       string        `json:"sort_by,omitempty" jsonschema:"Column or aggregation alias to sort by"`
	SortDesc     bool          `json:"sort_desc,omitempty" jsonschema:"Sort descending when true"`
	Limit        int           `json:"limit,omitempty" jsonschema:"Max rows to return (default 50, max 200)"`
	Offset       int           `json:"offset,omitempty" jsonschema:"Pagination offset"`
}

type QueryOutput struct {
	FileID           string           `json:"file_id"`
	Filename         string           `json:"filename"`
	Mode             string           `json:"mode"`
	SourceRowCount   int              `json:"source_row_count"`
	MatchedRowCount  int              `json:"matched_row_count"`
	ReturnedRowCount int              `json:"returned_row_count"`
	Columns          []string         `json:"columns"`
	Rows             []map[string]any `json:"rows"`
	Warnings         []string         `json:"warnings,omitempty"`
}

func (s *Store) Query(sessionID string, in QueryInput) (*QueryOutput, error) {
	ds, ok := s.Get(sessionID, in.FileID)
	if !ok {
		return nil, fmt.Errorf("file %q not found in current session", in.FileID)
	}

	if strings.ToLower(strings.TrimSpace(in.Mode)) == "schema" {
		sample := shortRows(ds.Rows[:min(5, len(ds.Rows))])
		return &QueryOutput{
			FileID:           ds.ID,
			Filename:         ds.Filename,
			Mode:             "schema",
			SourceRowCount:   ds.RowCount,
			MatchedRowCount:  ds.RowCount,
			ReturnedRowCount: len(sample),
			Columns:          ds.Columns,
			Rows:             sample,
		}, nil
	}

	if max(len(in.Filters), len(in.GroupBy), len(in.Aggregations)) > maxQueryList {
		return nil, fmt.Errorf("use at most %d filters, group_by columns and aggregations each", maxQueryList)
	}

	filters, err := checkQuery(ds.Columns, in)
	if err != nil {
		return nil, err
	}

	filtered := make([]map[string]any, 0, len(ds.Rows))
	for _, row := range ds.Rows {
		if matchesAll(row, filters) {
			filtered = append(filtered, row)
		}
	}

	var resultRows []map[string]any
	var warnings []string
	outCols := ds.Columns

	if len(in.GroupBy) > 0 || len(in.Aggregations) > 0 {
		resultRows, outCols = aggregateRows(filtered, in.GroupBy, in.Aggregations)
		warnings = notNumbers(filtered, in.Aggregations)
	} else {
		resultRows = filtered
	}

	if in.SortBy != "" {
		if !slices.Contains(outCols, in.SortBy) {
			return nil, fmt.Errorf("cannot sort by %q; the result has: %s", in.SortBy, shorten(strings.Join(outCols, ", "), 4*maxCell))
		}
		sortRows(resultRows, in.SortBy, in.SortDesc)
	}

	totalMatched := len(resultRows)
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	start := min(max(0, in.Offset), len(resultRows))
	resultRows = resultRows[start:min(start+min(limit, 200), len(resultRows))]

	resultRows = shortRows(resultRows)
	return &QueryOutput{
		FileID:           ds.ID,
		Filename:         ds.Filename,
		Mode:             "query",
		SourceRowCount:   ds.RowCount,
		MatchedRowCount:  totalMatched,
		ReturnedRowCount: len(resultRows),
		Columns:          outCols,
		Rows:             resultRows,
		Warnings:         warnings,
	}, nil
}

// shortRows copies rows for the model. It cuts long cells and leaves out rows after maxOutput bytes, so one
// answer cannot fill the context of the model.
func shortRows(rows []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	size := 0
	for _, row := range rows {
		short := make(map[string]any, len(row))
		for name, cell := range row {
			switch cell.(type) {
			case []any, map[string]any:
				if raw, err := json.Marshal(cell); err != nil || len(raw) > maxCell {
					cell = shorten(string(raw), maxCell)
				}
			case string, []byte:
				cell = shorten(fmt.Sprintf("%s", cell), maxCell)
			}
			short[name] = cell
			size += len(name) + len(Text(cell)) + 8
		}
		if size > maxOutput && len(out) > 0 {
			break
		}
		out = append(out, short)
	}
	return out
}

type rowFilter struct {
	column, op, text string
	number           float64
}

var filterOps = map[string]string{
	"": "eq", "=": "eq", "==": "eq", "eq": "eq", "!=": "neq", "neq": "neq", "contains": "contains",
	">": "gt", "gt": "gt", ">=": "gte", "gte": "gte", "<": "lt", "lt": "lt", "<=": "lte", "lte": "lte",
}

// checkQuery refuses unknown columns and operators. Without it a typing error would return a total
// over the wrong rows.
func checkQuery(columns []string, in QueryInput) ([]rowFilter, error) {
	column := func(name string) error {
		if !slices.Contains(columns, name) {
			return fmt.Errorf("the file has no column %q; its columns are: %s", name, shorten(strings.Join(columns, ", "), 4*maxCell))
		}
		return nil
	}
	filters := make([]rowFilter, len(in.Filters))
	for i, f := range in.Filters {
		if err := column(f.Column); err != nil {
			return nil, err
		}
		op, ok := filterOps[strings.ToLower(strings.TrimSpace(f.Op))]
		if !ok {
			return nil, fmt.Errorf("unknown filter operator %q (allowed: eq, neq, contains, gt, gte, lt, lte)", f.Op)
		}
		filters[i] = rowFilter{column: f.Column, op: op, text: f.Value}
		if slices.Contains([]string{"gt", "gte", "lt", "lte"}, op) {
			if filters[i].number, ok = Number(f.Value); !ok {
				return nil, fmt.Errorf("filter on %q needs a number, not %q", f.Column, f.Value)
			}
		}
	}
	for _, name := range in.GroupBy {
		if err := column(name); err != nil {
			return nil, err
		}
	}
	for _, a := range in.Aggregations {
		switch strings.ToLower(strings.TrimSpace(a.Op)) {
		case "count":
		case "sum", "avg", "min", "max":
			if err := column(a.Column); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown aggregation %q (allowed: sum, avg, min, max, count)", a.Op)
		}
	}
	return filters, nil
}

func (f rowFilter) equals(cell any) bool {
	if n, isNumber := cell.(float64); isNumber {
		if want, ok := Number(f.text); ok {
			return n == want
		}
	}
	return strings.EqualFold(Text(cell), f.text)
}

func matchesAll(row map[string]any, filters []rowFilter) bool {
	for _, f := range filters {
		val, ok := row[f.column]
		if !ok {
			return false
		}
		switch f.op {
		case "eq":
			ok = f.equals(val)
		case "neq":
			ok = !f.equals(val)
		case "contains":
			ok = strings.Contains(strings.ToLower(Text(val)), strings.ToLower(f.text))
		default:
			var n float64
			if n, ok = Number(val); ok {
				ok = f.op == "gt" && n > f.number || f.op == "gte" && n >= f.number ||
					f.op == "lt" && n < f.number || f.op == "lte" && n <= f.number
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func aggregateRows(rows []map[string]any, groupBy []string, aggs []Aggregation) ([]map[string]any, []string) {
	buckets := map[string][]map[string]any{}
	var order []string

	for _, r := range rows {
		var keyParts []string
		for _, col := range groupBy {
			keyParts = append(keyParts, Text(r[col]))
		}
		key := strings.Join(keyParts, "\x1f")
		if _, ok := buckets[key]; !ok {
			order = append(order, key)
		}
		buckets[key] = append(buckets[key], r)
	}

	if len(aggs) == 0 {
		aggs = []Aggregation{{Op: "count", Alias: "row_count"}}
	}

	outCols := append([]string(nil), groupBy...)
	aliases := make([]string, len(aggs))
	for i, a := range aggs {
		alias := a.Alias
		if alias == "" {
			if a.Column != "" {
				alias = fmt.Sprintf("%s_%s", strings.ToLower(a.Op), a.Column)
			} else {
				alias = strings.ToLower(a.Op)
			}
		}
		aliases[i] = alias
		outCols = append(outCols, alias)
	}

	out := make([]map[string]any, 0, len(order))
	for _, key := range order {
		group := buckets[key]
		rec := make(map[string]any, len(outCols))
		for _, col := range groupBy {
			rec[col] = group[0][col]
		}
		for i, a := range aggs {
			rec[aliases[i]] = computeAgg(group, a)
		}
		out = append(out, rec)
	}
	return out, outCols
}

// notNumbers names the columns where an aggregation leaves out cells that are neither empty nor numbers.
func notNumbers(rows []map[string]any, aggs []Aggregation) []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range aggs {
		if seen[a.Column] || strings.ToLower(strings.TrimSpace(a.Op)) == "count" {
			continue
		}
		seen[a.Column] = true
		skipped := 0
		for _, r := range rows {
			if _, ok := Number(r[a.Column]); !ok && r[a.Column] != nil && r[a.Column] != "" {
				skipped++
			}
		}
		if skipped > 0 {
			out = append(out, fmt.Sprintf("%d of %d cells in %q are not numbers and are left out", skipped, len(rows), a.Column))
		}
	}
	return out
}

func computeAgg(rows []map[string]any, a Aggregation) any {
	op := strings.ToLower(strings.TrimSpace(a.Op))
	if op == "count" {
		return len(rows)
	}
	var (
		sum   float64
		minV  = math.Inf(1)
		maxV  = math.Inf(-1)
		count int
	)
	for _, r := range rows {
		if v, ok := Number(r[a.Column]); ok {
			sum += v
			minV, maxV = min(minV, v), max(maxV, v)
			count++
		}
	}
	if count == 0 {
		return nil
	}
	switch op {
	case "sum":
		return finops.Round2(sum)
	case "avg":
		return finops.Round2(sum / float64(count))
	case "min":
		return minV
	case "max":
		return maxV
	default:
		return nil
	}
}

// sortRows reads each cell once, because parsing it in every comparison is slow for large files.
func sortRows(rows []map[string]any, col string, desc bool) {
	type cell struct {
		row    map[string]any
		number float64
		isNum  bool
		text   string
	}
	cells := make([]cell, len(rows))
	for i, r := range rows {
		n, ok := Number(r[col])
		cells[i] = cell{r, n, ok, Text(r[col])}
	}
	slices.SortStableFunc(cells, func(a, b cell) int {
		if desc {
			a, b = b, a
		}
		// Numbers come before text, so a mixed column has one clear order.
		switch {
		case a.isNum && b.isNum:
			return cmp.Compare(a.number, b.number)
		case a.isNum:
			return -1
		case b.isNum:
			return 1
		}
		return cmp.Compare(a.text, b.text)
	})
	for i, c := range cells {
		rows[i] = c.row
	}
}

// Text writes a cell as text. Numeric IDs must not turn into 1e+11.
func Text(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// Number converts a cell to a finite float; it accepts text such as "$1,234.50", "-$5" and "($5.00)".
func Number(v any) (float64, bool) {
	f, ok := toFloat(v)
	return f, ok && finops.Finite(f)
}

// A comma counts only between groups of three digits: "1.234,50" is not 1.2345.
var moneyRe = regexp.MustCompile(`^(\(?)\s*[$€£]?\s*([+-]?)\s*[$€£]?\s*(\d{1,3}(?:,\d{3})+(?:\.\d*)?|\d+(?:\.\d*)?|\.\d+)\s*[$€£]?\s*(\)?)$`)

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		if len(x) > maxNumber {
			return 0, false
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f, true
		}
		m := moneyRe.FindStringSubmatch(strings.TrimSpace(x))
		if m == nil || (m[1] == "(") != (m[4] == ")") {
			return 0, false
		}
		f, err := strconv.ParseFloat(strings.ReplaceAll(m[3], ",", ""), 64)
		if m[1] == "(" || m[2] == "-" {
			f = -f
		}
		return f, err == nil
	default:
		return 0, false
	}
}

func parseScalar(s string) any {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	// "nan" and "inf" parse as floats but are names here, and JSON cannot encode those values. Codes such
	// as 0042 and very long IDs stay text, because a number would change them.
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && finops.Finite(f) && !codeRe.MatchString(trimmed) {
		return f
	}
	return strings.Clone(trimmed) // the original shares its memory with the whole line
}

var codeRe = regexp.MustCompile(`^[+-]?(0\d+|\d{16,})$`)

// addRecord turns one text record into a row. Missing trailing cells become empty.
func (t *table) addRecord(headers []string, rec []any) error {
	row := make(map[string]any, len(headers))
	for i, col := range headers {
		if i < len(rec) {
			row[col] = rec[i]
		} else {
			row[col] = ""
		}
	}
	return t.add(row)
}

func checkColumns(names []string) error {
	if len(names) > maxColumns {
		return fmt.Errorf("the table has %d columns; the limit is %d", len(names), maxColumns)
	}
	for _, name := range names {
		if len(name) > maxName {
			return fmt.Errorf("the column name %q is too long; is the first row the header?", shorten(name, 40))
		}
	}
	return nil
}

// headerNames cleans the header row. A repeated name gets a number, so no column hides another one.
func headerNames(rec []string) ([]string, error) {
	if err := checkColumns(rec); err != nil {
		return nil, err
	}
	used := make(map[string]bool, len(rec))
	names := make([]string, len(rec))
	for i, name := range rec {
		name = strings.Clone(strings.TrimSpace(strings.TrimPrefix(name, "\ufeff")))
		unique := name
		for n := 2; used[unique]; n++ {
			unique = fmt.Sprintf("%s (%d)", name, n)
		}
		used[unique] = true
		names[i] = unique
	}
	return names, nil
}

// shorten cuts text to at most n bytes and keeps its characters whole.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const mark = "…"
	return strings.ToValidUTF8(s[:n-len(mark)], "") + mark
}

func parseDelimited(data []byte, comma rune) ([]string, table, error) {
	var t table
	if err := checkDelimiters(data, byte(comma)); err != nil {
		return nil, t, err
	}
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = comma
	r.FieldsPerRecord = -1
	headers, err := r.Read()
	if err != nil {
		return nil, t, err
	}
	if headers, err = headerNames(headers); err != nil {
		return nil, t, err
	}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			return headers, t, nil
		}
		if err != nil {
			return nil, t, err
		}
		cells := make([]any, min(len(rec), len(headers)))
		for i := range cells {
			cells[i] = parseScalar(rec[i])
		}
		if err := t.addRecord(headers, cells); err != nil {
			return nil, t, err
		}
	}
}

// checkDelimiters refuses a line with far too many cells: the reader keeps a whole line in memory
// before its cells can be counted.
func checkDelimiters(data []byte, comma byte) error {
	quoted, n := false, 0
	for _, c := range data {
		switch {
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '\n':
			n = 0
		case c == comma:
			if n++; n > 20*maxColumns {
				return fmt.Errorf("a row has too many cells; the limit is %d", maxColumns)
			}
		}
	}
	return nil
}

// parseJSON reads an array of objects, or objects one after another.
func parseJSON(data []byte) ([]string, table, error) {
	var t table
	dec := json.NewDecoder(bytes.NewReader(data))
	isArray := bytes.HasPrefix(bytes.TrimSpace(data), []byte("["))
	if isArray {
		if _, err := dec.Token(); err != nil {
			return nil, t, err
		}
	}
	colSet := make(map[string]struct{})
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, t, err
		}
		if len(raw) > maxJSONRow {
			return nil, t, ErrTooLarge
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, t, err
		}
		if err := t.add(row); err != nil {
			return nil, t, err
		}
		for k := range row {
			if _, known := colSet[k]; known {
				continue
			}
			colSet[k] = struct{}{}
			if err := checkColumns([]string{k}); err != nil {
				return nil, t, err
			}
		}
		if len(colSet) > maxColumns {
			return nil, t, fmt.Errorf("the table has more than %d columns", maxColumns)
		}
	}
	if isArray {
		if _, err := dec.Token(); err != nil {
			return nil, t, err
		}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, t, fmt.Errorf("unexpected data after the last row")
	}
	return slices.Sorted(maps.Keys(colSet)), t, nil
}

func parseXLSX(data []byte) ([]string, table, error) {
	var t table
	if err := checkWorkbook(data); err != nil {
		return nil, t, err
	}
	// The library leaves its files behind when it rejects a workbook.
	dir, err := os.MkdirTemp("", "workbook")
	if err != nil {
		return nil, t, err
	}
	defer os.RemoveAll(dir)
	f, err := excelize.OpenReader(bytes.NewReader(data), excelize.Options{
		UnzipSizeLimit: maxWorkbook, UnzipXMLSizeLimit: 1 << 20, TmpDir: dir,
	})
	if err != nil {
		return nil, t, err
	}
	defer f.Close()
	sheets := f.GetSheetList()
	if len(sheets) == 0 {
		return nil, t, fmt.Errorf("workbook contains no sheets")
	}
	sheet, err := f.Rows(sheets[0])
	if err != nil {
		return nil, t, err
	}
	defer sheet.Close()
	// The second reader gives the stored values: a shown value can be rounded or have a currency sign.
	stored, err := f.Rows(sheets[0])
	if err != nil {
		return nil, t, err
	}
	defer stored.Close()
	props, err := f.GetWorkbookProps()
	if err != nil {
		return nil, t, err
	}
	from1904 := props.Date1904 != nil && *props.Date1904
	var headers []string
	start := time.Now()
	for sheet.Next() && stored.Next() {
		if time.Since(start) > maxParseTime {
			return nil, t, ErrTooLarge
		}
		rec, err := sheet.Columns()
		if err != nil {
			return nil, t, err
		}
		raw, err := stored.Columns(excelize.Options{RawCellValue: true})
		if err != nil {
			return nil, t, err
		}
		if len(rec) > maxColumns {
			return nil, t, fmt.Errorf("a row has %d cells; the limit is %d", len(rec), maxColumns)
		}
		switch {
		case len(rec) == 0: // a blank line
		case headers == nil:
			if headers, err = headerNames(rec); err != nil {
				return nil, t, err
			}
		default:
			cells := make([]any, min(len(rec), len(raw), len(headers)))
			for i := range cells {
				cells[i] = excelCell(rec[i], raw[i], from1904)
			}
			if err := t.addRecord(headers, cells); err != nil {
				return nil, t, err
			}
		}
	}
	if err := sheet.Error(); err != nil {
		return nil, t, err
	}
	if headers == nil {
		return nil, t, fmt.Errorf("first sheet is empty")
	}
	return headers, t, nil
}

// Both 11/2 and one half as 1/2 look like this, but only a date has a large stored value.
var shownDay = regexp.MustCompile(`^\d{1,2}[-/]\d{1,2}$`)

var shownDate = regexp.MustCompile(`(?i)\d{1,4}[-/.]\d{1,2}[-/.]\d{2,4}|\d:\d\d|\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)`)

// A time or a duration without a date.
var shownTime = regexp.MustCompile(`(?i)^\d+:\d\d(:\d\d)?( [ap]m)?$`)

// excelCell takes a number from the stored value and writes a date as YYYY-MM-DD. Excel stores a date
// as a number of days, so only the shown value tells them apart.
func excelCell(shown, stored string, from1904 bool) any {
	n, err := strconv.ParseFloat(stored, 64)
	if err != nil || shown == stored || shown == "TRUE" || shown == "FALSE" || codeRe.MatchString(shown) {
		return parseScalar(shown)
	}
	if shownTime.MatchString(shown) {
		return shown
	}
	at, err := excelize.ExcelDateToTime(n, from1904)
	if !shownDate.MatchString(shown) && !(n > 20_000 && shownDay.MatchString(shown)) {
		// Formats such as yyyy-mm show the year of the date, and a plain number does not.
		number, ok := Number(shown)
		if err != nil || !strings.Contains(shown, strconv.Itoa(at.Year())) || ok && math.Abs(number-n) <= 1 {
			return parseScalar(stored)
		}
	}
	if err != nil {
		return parseScalar(shown)
	}
	if at = at.Round(time.Second); at.Equal(at.Truncate(24 * time.Hour)) {
		return at.Format(time.DateOnly)
	}
	return dateTime(at)
}

// checkWorkbook refuses large parts that the library loads in full. Tables and texts are read in small pieces.
func checkWorkbook(data []byte) error {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	var total uint64
	for _, part := range z.File {
		name := strings.ToLower(strings.ReplaceAll(part.Name, `\`, "/"))
		total += part.UncompressedSize64
		inPieces := strings.HasPrefix(name, "xl/worksheets/sheet") || name == "xl/sharedstrings.xml"
		isXML := strings.HasSuffix(name, ".xml") || strings.HasSuffix(name, ".rels") || strings.HasSuffix(name, ".vml")
		if part.UncompressedSize64 > maxWorkbook || total > maxWorkbook || isXML && !inPieces && part.UncompressedSize64 > maxWorkbookPart {
			return ErrTooLarge
		}
		if inPieces || name == "xl/styles.xml" {
			if err := checkTags(part); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkTags limits what the library builds from one part: the number of texts, the tags inside one text
// or cell, and the length of one tag.
func checkTags(part *zip.File) error {
	f, err := part.Open()
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	texts, inside, size := 0, -1, 0 // inside counts the tags in a cell or text, -1 is outside
	name := make([]byte, 0, 16)
	reading, inTag := false, false
	for {
		c, err := r.ReadByte()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		size++
		switch {
		case c == 0 || reading && c == '!':
			// Text in UTF-16, comments and CDATA could hide tags. Spreadsheet programs do not write them here.
			return errors.New("the workbook uses unusual XML; save it again as XLSX or CSV")
		case c == '<':
			name, reading, inTag, size = name[:0], true, true, 0
			if inside >= 0 {
				if inside++; inside > maxCellTags {
					return ErrTooLarge
				}
			}
		case reading && c == ':': // a prefix such as x:row
			if len(name) > 0 && name[0] == '/' {
				name = name[:1]
			} else {
				name = name[:0]
			}
		case reading && (c <= ' ' || c == '>' || c == '/' && len(name) > 0):
			reading = false
			switch string(name) {
			case "si":
				if texts++; texts > maxTexts {
					return ErrTooLarge
				}
				inside = 0
			case "c":
				inside = 0
			case "/si", "/c", "/row", "/sheetData":
				inside = -1
			}
		case reading && len(name) < cap(name):
			name = append(name, c)
		}
		if c == '>' {
			inTag, size = false, 0
		}
		if inTag && size > maxTag || size > maxTagText {
			return ErrTooLarge
		}
	}
}
