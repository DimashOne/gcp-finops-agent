package artifacts

import (
	"bytes"
	"cmp"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/xuri/excelize/v2"
)

const (
	ArtifactTTL = 24 * time.Hour

	// For all users together. The oldest files of whoever has the most go first.
	maxArtifacts      = 500
	maxArtifactMemory = 100 << 20
)

type Kind string

const (
	KindChart  Kind = "chart"
	KindScript Kind = "script"
	KindReport Kind = "report"
)

type Artifact struct {
	ID          string    `json:"id"`
	SessionID   string    `json:"session_id"`
	Kind        Kind      `json:"kind"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"content_type"`
	Description string    `json:"description,omitempty"`
	SizeBytes   int       `json:"size_bytes"`
	CreatedAt   time.Time `json:"created_at"`
	Data        []byte    `json:"-"`
	// ChartOption holds validated ECharts JSON when Kind == KindChart.
	ChartOption map[string]any `json:"chart_option,omitempty"`
}

// Store holds session-scoped downloadable artifacts (scripts, XLSX/CSV reports, ECharts specs).
type Store struct {
	mu    sync.RWMutex
	items map[string]*Artifact
}

func NewStore() *Store {
	return &Store{items: make(map[string]*Artifact)}
}

func (s *Store) create(a *Artifact) *Artifact {
	a.ID = string(a.Kind) + "_" + uuid.NewV4().String()[:8]
	a.SizeBytes = len(a.Data)
	a.CreatedAt = time.Now().UTC()
	return s.put(a)
}

func (s *Store) put(a *Artifact) *Artifact {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[a.ID] = a
	total := s.dropExpired()
	used := map[string]int{}
	for _, item := range s.items {
		used[item.SessionID] += item.share()
	}
	for len(s.items) > maxArtifacts || total > maxArtifactMemory {
		var oldest *Artifact
		for _, item := range s.items {
			if item == a {
				continue
			}
			if oldest == nil || used[item.SessionID] > used[oldest.SessionID] ||
				used[item.SessionID] == used[oldest.SessionID] && item.CreatedAt.Before(oldest.CreatedAt) {
				oldest = item
			}
		}
		if oldest == nil {
			break
		}
		total -= oldest.SizeBytes
		used[oldest.SessionID] -= oldest.share()
		delete(s.items, oldest.ID)
	}
	return a
}

// share is the part of both limits that one file takes.
func (a *Artifact) share() int { return a.SizeBytes + maxArtifactMemory/maxArtifacts }

func (s *Store) dropExpired() (total int) {
	for id, a := range s.items {
		if time.Since(a.CreatedAt) > ArtifactTTL {
			delete(s.items, id)
			continue
		}
		total += a.SizeBytes
	}
	return total
}

// Get retrieves an artifact only if owned by sessionID and not expired.
func (s *Store) Get(sessionID, id string) (*Artifact, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.items[id]
	if !ok || a.SessionID != sessionID || time.Since(a.CreatedAt) > ArtifactTTL {
		return nil, false
	}
	return a, true
}

type ChartPoint struct {
	Name  string  `json:"name" jsonschema:"Category or X-axis label"`
	Value float64 `json:"value" jsonschema:"Numeric value"`
}

type ChartInput struct {
	Type       string `json:"type" jsonschema:"Chart type: bar, horizontal_bar, line, pie, treemap. A pie with more than 9 points shows the 8 largest and adds up the rest as Other"`
	Title      string `json:"title" jsonschema:"Short chart title"`
	SeriesName string `json:"series_name" jsonschema:"Series label, e.g. 'Monthly Cost (USD)'"`
	// Named by content: a horizontal bar chart has the categories on the vertical axis.
	CategoryAxis string       `json:"category_axis_name,omitempty" jsonschema:"What the points are, e.g. Day. Not shown on a horizontal_bar"`
	ValueAxis    string       `json:"value_axis_name,omitempty" jsonschema:"What the values are, with the unit, e.g. Cost (USD)"`
	Data         []ChartPoint `json:"data" jsonschema:"Ordered data points (1 to 100 items)"`
}

func (s *Store) CreateChart(sessionID string, in ChartInput) (*Artifact, error) {
	if len(in.Data) == 0 || len(in.Data) > 100 {
		return nil, fmt.Errorf("chart data must contain between 1 and 100 points")
	}
	chartType := strings.ToLower(strings.TrimSpace(in.Type))
	names := make([]string, len(in.Data))
	values := make([]float64, len(in.Data))
	for i, pt := range in.Data {
		names[i] = pt.Name
		values[i] = pt.Value
	}

	opt := map[string]any{
		"title":   map[string]any{"text": in.Title, "left": "left"},
		"tooltip": map[string]any{"trigger": "axis"},
	}

	switch chartType {
	case "bar", "line":
		opt["xAxis"] = map[string]any{"type": "category", "data": names, "name": in.CategoryAxis}
		opt["yAxis"] = map[string]any{"type": "value", "name": in.ValueAxis, "axisLabel": map[string]any{"hideOverlap": true}}
		opt["series"] = []map[string]any{{"name": in.SeriesName, "type": chartType, "data": values, "smooth": chartType == "line"}}
	case "horizontal_bar":
		opt["xAxis"] = map[string]any{"type": "value", "name": in.ValueAxis, "nameLocation": "middle", "nameGap": 32, "axisLabel": map[string]any{"hideOverlap": true}}
		opt["yAxis"] = map[string]any{"type": "category", "data": names, "inverse": true, "axisLabel": map[string]any{"interval": 0}}
		opt["series"] = []map[string]any{{"name": in.SeriesName, "type": "bar", "data": values}}
	case "pie":
		opt["tooltip"] = map[string]any{"trigger": "item"}
		opt["legend"] = map[string]any{"show": false}
		opt["series"] = []map[string]any{{"name": in.SeriesName, "type": "pie", "data": pieSlices(in.Data)}}
		opt["media"] = pieLayouts()
	case "treemap":
		opt["tooltip"] = map[string]any{"trigger": "item"}
		opt["series"] = []map[string]any{{"name": in.SeriesName, "type": "treemap", "data": in.Data}}
	default:
		return nil, fmt.Errorf("unsupported chart type %q (allowed: bar, horizontal_bar, line, pie, treemap)", in.Type)
	}

	raw, err := json.MarshalIndent(opt, "", "  ")
	if err != nil {
		return nil, err
	}
	return s.create(&Artifact{
		SessionID:   sessionID,
		Kind:        KindChart,
		Filename:    safeFilename(in.Title, ".json"),
		ContentType: "application/json",
		Description: in.Title,
		Data:        raw,
		ChartOption: opt,
	}), nil
}

// maxSlices is the number of colors in the chart theme. After that they repeat.
const maxSlices = 9

// pieSlices keeps the largest points in their order and adds up the rest, so no color is used twice.
func pieSlices(data []ChartPoint) []map[string]any {
	byValue := make([]int, 0, len(data))
	for i, pt := range data {
		if name := strings.ToLower(strings.TrimSpace(pt.Name)); name != "other" && !strings.HasPrefix(name, "other ") {
			byValue = append(byValue, i)
		}
	}
	slices.SortStableFunc(byValue, func(a, b int) int { return cmp.Compare(data[b].Value, data[a].Value) })
	keep := map[int]bool{}
	for _, i := range byValue[:min(len(byValue), maxSlices-1)] {
		keep[i] = true
	}

	items := make([]map[string]any, 0, maxSlices)
	other := 0.0
	for i, pt := range data {
		if len(data) <= maxSlices || keep[i] {
			items = append(items, map[string]any{"name": pt.Name, "value": pt.Value})
		} else {
			other += pt.Value
		}
	}
	if len(data) > maxSlices {
		items = append(items, map[string]any{
			"name": "Other", "value": math.Round(other*1e6) / 1e6, "itemStyle": map[string]any{"color": "#8a94a8"},
		})
	}
	return items
}

// pieLayouts puts the names around a wide pie. A narrow one has no room for them, so it gets a list on the right.
// The entry without a query applies when no other entry matches.
func pieLayouts() []map[string]any {
	return []map[string]any{
		{
			"query": map[string]any{"maxWidth": 500},
			"option": map[string]any{
				"legend": map[string]any{
					"show": true, "type": "scroll", "orient": "vertical", "left": "50%", "top": "middle",
					"itemWidth": 12, "itemHeight": 12, "itemGap": 8,
					"textStyle": map[string]any{"width": 105, "overflow": "break", "fontSize": 11},
				},
				"series": []map[string]any{{
					"center": []string{"24%", "50%"}, "radius": []string{"24%", "48%"}, "minShowLabelAngle": 25, "percentPrecision": 0,
					"label": map[string]any{"position": "inside", "formatter": "{d}%", "fontSize": 10},
				}},
			},
		},
		{
			"query":  map[string]any{"maxWidth": 260},
			"option": map[string]any{"legend": map[string]any{"textStyle": map[string]any{"width": 75}}},
		},
		{
			"option": map[string]any{
				"legend": map[string]any{"show": false},
				"series": []map[string]any{{
					"center": []string{"50%", "50%"}, "radius": []string{"40%", "70%"}, "minShowLabelAngle": 0,
					"label": map[string]any{"position": "outside", "formatter": "{b}", "fontSize": 12},
				}},
			},
		},
	}
}

type ScriptInput struct {
	Language    string `json:"language" jsonschema:"Script format: terraform (.tf), bash (.sh for gcloud), or yaml (.yaml for GKE/K8s)"`
	Filename    string `json:"filename,omitempty" jsonschema:"Optional filename"`
	Description string `json:"description" jsonschema:"Short summary of what this script does"`
	Content     string `json:"content" jsonschema:"Complete ready-to-review script or template code"`
}

func (s *Store) CreateScript(sessionID string, in ScriptInput) (*Artifact, error) {
	if strings.TrimSpace(in.Content) == "" {
		return nil, fmt.Errorf("script content cannot be empty")
	}
	var ext, ct string
	switch strings.ToLower(strings.TrimSpace(in.Language)) {
	case "terraform", "tf", "hcl":
		ext, ct = ".tf", "text/plain; charset=utf-8"
	case "yaml", "yml", "k8s":
		ext, ct = ".yaml", "text/yaml; charset=utf-8"
	default:
		ext, ct = ".sh", "text/x-shellscript; charset=utf-8"
	}

	base := in.Filename
	if base == "" {
		base = in.Description
	}
	fname := safeFilename(base, ext)
	raw := []byte(in.Content)
	return s.create(&Artifact{
		SessionID:   sessionID,
		Kind:        KindScript,
		Filename:    fname,
		ContentType: ct,
		Description: in.Description,
		Data:        raw,
	}), nil
}

type ReportSheet struct {
	Name    string   `json:"name" jsonschema:"Sheet name"`
	Notes   string   `json:"notes,omitempty" jsonschema:"Optional context/caveats for this sheet"`
	Columns []string `json:"columns" jsonschema:"Column headers"`
	Rows    [][]any  `json:"rows" jsonschema:"Row values matching columns"`
}

type ReportInput struct {
	Format   string        `json:"format" jsonschema:"Output format: xlsx or csv"`
	Title    string        `json:"title" jsonschema:"Report title"`
	Filename string        `json:"filename,omitempty"`
	Sheets   []ReportSheet `json:"sheets" jsonschema:"1 to 10 sheets (CSV exports first sheet)"`
}

// csvText keeps a spreadsheet from running text as a formula: names and labels in billing data are
// written by other people. Plain numbers stay as they are.
func csvText(s string) string {
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return s
	}
	return formulaRe.ReplaceAllString(s, "$1'$2")
}

// Some spreadsheets also split a line at semicolons or tabs, so a formula can start inside a cell.
var formulaRe = regexp.MustCompile(`((?:^|[;\t\r\n])\s*)([=+\-@])`)

func csvCell(cell any) string {
	switch v := cell.(type) {
	case nil:
		return ""
	case string:
		return csvText(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return csvText(fmt.Sprint(cell))
}

const notesSheet = "Notes"

// sheetName makes a name that Excel accepts and no other sheet has. Excel ignores case in names.
func sheetName(name string, used map[string]bool) string {
	name = strings.Trim(strings.Map(func(r rune) rune {
		if strings.ContainsRune(`:\/?*[]`, r) {
			return '-'
		}
		return r
	}, name), "' ")
	runes := []rune(cmp.Or(name, "Sheet"))
	for i := 1; ; i++ {
		suffix := ""
		if i > 1 {
			suffix = fmt.Sprintf(" (%d)", i)
		}
		unique := string(runes[:min(len(runes), 31-len(suffix))]) + suffix
		if key := strings.ToLower(unique); !used[key] {
			used[key] = true
			return unique
		}
	}
}

func (s *Store) CreateDataReport(sessionID string, in ReportInput) (*Artifact, error) {
	if len(in.Sheets) == 0 || len(in.Sheets) > 10 {
		return nil, fmt.Errorf("report must include 1 to 10 sheets")
	}
	format := strings.ToLower(strings.TrimSpace(in.Format))
	if format == "" {
		format = "xlsx"
	}

	var (
		raw []byte
		ext string
		ct  string
	)

	switch format {
	case "csv":
		sh := in.Sheets[0]
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		header := make([]string, len(sh.Columns))
		for i, c := range sh.Columns {
			header[i] = csvText(c)
		}
		if err := w.Write(header); err != nil {
			return nil, err
		}
		for _, r := range sh.Rows {
			rec := make([]string, len(r))
			for i, cell := range r {
				rec[i] = csvCell(cell)
			}
			if err := w.Write(rec); err != nil {
				return nil, err
			}
		}
		w.Flush()
		if err := w.Error(); err != nil {
			return nil, err
		}
		raw, ext, ct = buf.Bytes(), ".csv", "text/csv; charset=utf-8"

	case "xlsx":
		f := excelize.NewFile()
		defer f.Close()
		var err error
		used := map[string]bool{strings.ToLower(notesSheet): true}
		var notes [][]any
		notes = append(notes, []any{"Report", in.Title}, []any{"Generated UTC", time.Now().UTC().Format(time.RFC3339)})

		for idx, sh := range in.Sheets {
			name := sh.Name
			if name == "" {
				name = fmt.Sprintf("Sheet%d", idx+1)
			}
			name = sheetName(name, used)
			if idx == 0 {
				err = f.SetSheetName("Sheet1", name)
			} else {
				_, err = f.NewSheet(name)
			}
			if err != nil {
				return nil, err
			}
			if err := f.SetSheetRow(name, "A1", &sh.Columns); err != nil {
				return nil, err
			}
			for rIdx, row := range sh.Rows {
				if err := f.SetSheetRow(name, fmt.Sprintf("A%d", rIdx+2), &row); err != nil {
					return nil, err
				}
			}
			if sh.Notes != "" {
				notes = append(notes, []any{name, sh.Notes})
			}
		}
		if _, err := f.NewSheet(notesSheet); err != nil {
			return nil, err
		}
		for rIdx, nr := range notes {
			if err := f.SetSheetRow(notesSheet, fmt.Sprintf("A%d", rIdx+1), &nr); err != nil {
				return nil, err
			}
		}
		var buf bytes.Buffer
		if err := f.Write(&buf); err != nil {
			return nil, err
		}
		raw, ext, ct = buf.Bytes(), ".xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"

	default:
		return nil, fmt.Errorf("unsupported report format %q (allowed: xlsx, csv)", in.Format)
	}

	base := in.Filename
	if base == "" {
		base = in.Title
	}
	return s.create(&Artifact{
		SessionID:   sessionID,
		Kind:        KindReport,
		Filename:    safeFilename(base, ext),
		ContentType: ct,
		Description: in.Title,
		Data:        raw,
	}), nil
}

var nonSlugRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func safeFilename(base, ext string) string {
	clean := strings.TrimSpace(filepath.Base(base))
	clean = strings.TrimSuffix(clean, filepath.Ext(clean))
	clean = nonSlugRe.ReplaceAllString(clean, "-")
	clean = strings.Trim(clean, "-.")
	if clean == "" {
		clean = "finops-artifact"
	}
	if len(clean) > 64 {
		clean = clean[:64]
	}
	return strings.ToLower(clean) + ext
}
