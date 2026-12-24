package uploads

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/parquet-go/parquet-go"
	"github.com/xuri/excelize/v2"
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

	ext := strings.ToLower(filepath.Ext(filename))
	var (
		cols []string
		rows table
		err  error
	)
	s.parsing.Lock()
	defer s.parsing.Unlock()

	switch ext {
	case ".csv":
		cols, rows, err = parseDelimited(data, ',')
	case ".tsv":
		cols, rows, err = parseDelimited(data, '\t')
	case ".json", ".jsonl", ".ndjson":
		cols, rows, err = parseJSON(data)
	case ".xlsx":
		cols, rows, err = parseXLSX(data)
	case ".parquet":
		cols, rows, err = parseParquet(data)
	default:
		return nil, fmt.Errorf("unsupported file format %q (supported: .csv, .tsv, .json, .jsonl, .xlsx, .parquet)", ext)
	}
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", filename, err)
	}

	ds := &Dataset{
		ID:         "file_" + uuid.NewString()[:8],
		SessionID:  sessionID,
		Filename:   filepath.Base(filename),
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
}

func (s *Store) Query(sessionID string, in QueryInput) (*QueryOutput, error) {
	ds, ok := s.Get(sessionID, in.FileID)
	if !ok {
		return nil, fmt.Errorf("file %q not found in current session", in.FileID)
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = "query"
	}
	if mode == "schema" {
		sampleN := min(5, len(ds.Rows))
		return &QueryOutput{
			FileID:           ds.ID,
			Filename:         ds.Filename,
			Mode:             "schema",
			SourceRowCount:   ds.RowCount,
			MatchedRowCount:  ds.RowCount,
			ReturnedRowCount: sampleN,
			Columns:          ds.Columns,
			Rows:             ds.Rows[:sampleN],
		}, nil
	}

	if max(len(in.Filters), len(in.GroupBy), len(in.Aggregations)) > maxQueryList {
		return nil, fmt.Errorf("use at most %d filters, group_by columns and aggregations each", maxQueryList)
	}

	filtered := make([]map[string]any, 0, len(ds.Rows))
	for _, row := range ds.Rows {
		if matchesAll(row, in.Filters) {
			filtered = append(filtered, row)
		}
	}

	var resultRows []map[string]any
	outCols := ds.Columns

	if len(in.GroupBy) > 0 || len(in.Aggregations) > 0 {
		resultRows, outCols = aggregateRows(filtered, in.GroupBy, in.Aggregations)
	} else {
		resultRows = filtered
	}

	if in.SortBy != "" {
		sortRows(resultRows, in.SortBy, in.SortDesc)
	}

	totalMatched := len(resultRows)
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := max(0, in.Offset)
	if offset >= len(resultRows) {
		resultRows = []map[string]any{}
	} else {
		end := min(offset+limit, len(resultRows))
		resultRows = resultRows[offset:end]
	}

	return &QueryOutput{
		FileID:           ds.ID,
		Filename:         ds.Filename,
		Mode:             "query",
		SourceRowCount:   ds.RowCount,
		MatchedRowCount:  totalMatched,
		ReturnedRowCount: len(resultRows),
		Columns:          outCols,
		Rows:             resultRows,
	}, nil
}

func matchesAll(row map[string]any, filters []Filter) bool {
	for _, f := range filters {
		val, exists := row[f.Column]
		if !exists {
			return false
		}
		strVal := fmt.Sprint(val)
		op := strings.ToLower(strings.TrimSpace(f.Op))
		switch op {
		case "", "eq", "=":
			if !strings.EqualFold(strVal, f.Value) {
				return false
			}
		case "neq", "!=":
			if strings.EqualFold(strVal, f.Value) {
				return false
			}
		case "contains":
			if !strings.Contains(strings.ToLower(strVal), strings.ToLower(f.Value)) {
				return false
			}
		case "gt", "gte", "lt", "lte":
			a, okA := Number(val)
			b, errB := strconv.ParseFloat(f.Value, 64)
			if !okA || errB != nil {
				return false
			}
			if op == "gt" && !(a > b) {
				return false
			}
			if op == "gte" && !(a >= b) {
				return false
			}
			if op == "lt" && !(a < b) {
				return false
			}
			if op == "lte" && !(a <= b) {
				return false
			}
		}
	}
	return true
}

func aggregateRows(rows []map[string]any, groupBy []string, aggs []Aggregation) ([]map[string]any, []string) {
	type bucket struct {
		keyVals map[string]any
		rows    []map[string]any
	}
	buckets := make(map[string]*bucket)
	var order []string

	for _, r := range rows {
		var keyParts []string
		kv := make(map[string]any, len(groupBy))
		for _, col := range groupBy {
			v := r[col]
			kv[col] = v
			keyParts = append(keyParts, fmt.Sprint(v))
		}
		key := strings.Join(keyParts, "\x1f")
		b, ok := buckets[key]
		if !ok {
			b = &bucket{keyVals: kv}
			buckets[key] = b
			order = append(order, key)
		}
		b.rows = append(b.rows, r)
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
		b := buckets[key]
		rec := make(map[string]any, len(outCols))
		for _, col := range groupBy {
			rec[col] = b.keyVals[col]
		}
		for i, a := range aggs {
			rec[aliases[i]] = computeAgg(b.rows, a)
		}
		out = append(out, rec)
	}
	return out, outCols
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
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
			count++
		}
	}
	if count == 0 {
		return nil
	}
	switch op {
	case "sum":
		return math.Round(sum*100) / 100
	case "avg":
		return math.Round((sum/float64(count))*100) / 100
	case "min":
		return minV
	case "max":
		return maxV
	default:
		return nil
	}
}

func sortRows(rows []map[string]any, col string, desc bool) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, okA := Number(rows[i][col])
		b, okB := Number(rows[j][col])
		var less bool
		if okA && okB {
			less = a < b
		} else {
			less = fmt.Sprint(rows[i][col]) < fmt.Sprint(rows[j][col])
		}
		if desc {
			return !less
		}
		return less
	})
}

// Number converts a cell to a float; it accepts "$1,234.50" strings.
func Number(v any) (float64, bool) {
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
		cleaned := strings.TrimSpace(strings.TrimPrefix(x, "$"))
		cleaned = strings.ReplaceAll(cleaned, ",", "")
		f, err := strconv.ParseFloat(cleaned, 64)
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
	// "nan" and "inf" parse as floats but are names here, and JSON cannot encode those values.
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f
	}
	return trimmed
}

// addRecord turns one text record into a row. Missing trailing cells become empty.
func (t *table) addRecord(headers, rec []string) error {
	row := make(map[string]any, len(headers))
	for i, col := range headers {
		if i < len(rec) {
			row[col] = parseScalar(rec[i])
		} else {
			row[col] = ""
		}
	}
	return t.add(row)
}

func checkColumns(n int) error {
	if n > maxColumns {
		return fmt.Errorf("the table has %d columns; the limit is %d", n, maxColumns)
	}
	return nil
}

func parseDelimited(data []byte, comma rune) ([]string, table, error) {
	var t table
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = comma
	r.FieldsPerRecord = -1
	headers, err := r.Read()
	if err != nil {
		return nil, t, err
	}
	if err := checkColumns(len(headers)); err != nil {
		return nil, t, err
	}
	for i := range headers {
		headers[i] = strings.TrimSpace(strings.TrimPrefix(headers[i], "\ufeff"))
	}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			return headers, t, nil
		}
		if err != nil {
			return nil, t, err
		}
		if err := t.addRecord(headers, rec); err != nil {
			return nil, t, err
		}
	}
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
			colSet[k] = struct{}{}
		}
		if err := checkColumns(len(colSet)); err != nil {
			return nil, t, err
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
	f, err := excelize.OpenReader(bytes.NewReader(data), excelize.Options{UnzipSizeLimit: 100 << 20, UnzipXMLSizeLimit: 16 << 20})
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
	var headers []string
	start := time.Now()
	for sheet.Next() {
		if time.Since(start) > maxParseTime {
			return nil, t, ErrTooLarge
		}
		rec, err := sheet.Columns()
		if err != nil {
			return nil, t, err
		}
		if err := checkColumns(len(rec)); err != nil {
			return nil, t, err
		}
		switch {
		case len(rec) == 0: // a blank line
		case headers == nil:
			headers = rec
		default:
			if err := t.addRecord(headers, rec); err != nil {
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

func parseParquet(data []byte) ([]string, table, error) {
	var t table
	pf, err := parquet.OpenFile(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, t, err
	}
	fields := pf.Schema().Fields()
	if err := checkColumns(len(fields)); err != nil {
		return nil, t, err
	}
	cols := make([]string, len(fields))
	for i, f := range fields {
		cols[i] = f.Name()
	}
	// Repeated values compress to almost nothing, so check the counts before reading.
	var values, unpacked int64
	for _, group := range pf.Metadata().RowGroups {
		for _, chunk := range group.Columns {
			values += chunk.MetaData.NumValues
			unpacked += chunk.MetaData.TotalUncompressedSize
		}
	}
	if values*cellMemory > maxFileMemory || pf.NumRows()*mapMemory > maxFileMemory || unpacked > maxFileMemory {
		return nil, t, ErrTooLarge
	}

	reader := parquet.NewReader(pf)
	defer reader.Close()
	for {
		m := make(map[string]any, len(cols))
		err := reader.Read(&m)
		if err == io.EOF {
			return cols, t, nil
		}
		if err != nil {
			return nil, t, err
		}
		if err := t.add(m); err != nil {
			return nil, t, err
		}
	}
}
