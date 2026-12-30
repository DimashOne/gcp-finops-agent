package uploads

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
	"github.com/xuri/excelize/v2"
)

// allocated returns how much memory an upload took from start to end.
func allocated(t *testing.T, name string, data []byte) (int, error) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := NewStore().Add("s", name, data)
	runtime.ReadMemStats(&after)
	return int(after.TotalAlloc-before.TotalAlloc) >> 20, err
}

// forge changes the totals at the end of a Parquet file.
func forge(t *testing.T, file []byte) []byte {
	t.Helper()
	size := int(binary.LittleEndian.Uint32(file[len(file)-8:]))
	body, footer := file[:len(file)-8-size], file[len(file)-8-size:len(file)-8]
	var meta format.FileMetaData
	protocol := new(thrift.CompactProtocol)
	if err := thrift.Unmarshal(protocol, footer, &meta); err != nil {
		t.Fatal(err)
	}
	for _, group := range meta.RowGroups {
		for i := range group.Columns {
			group.Columns[i].MetaData.NumValues = 1
			group.Columns[i].MetaData.TotalUncompressedSize = 1
		}
	}
	footer, err := thrift.Marshal(protocol, &meta)
	if err != nil {
		t.Fatal(err)
	}
	out := append(bytes.Clone(body), footer...)
	return append(binary.LittleEndian.AppendUint32(out, uint32(len(footer))), "PAR1"...)
}

func parquetFile[T any](t *testing.T, rows []T, options ...parquet.WriterOption) []byte {
	t.Helper()
	var b bytes.Buffer
	w := parquet.NewGenericWriter[T](&b, options...)
	if _, err := w.Write(rows); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestParquetTotalsAreNotTrusted(t *testing.T) {
	type list struct {
		Cost []int64 `parquet:"cost,zstd,dict"`
	}
	type repeated struct {
		Name []string `parquet:"name,snappy,dict"`
	}
	names := slices.Repeat([]string{strings.Repeat("x", 100_000)}, 100_000)
	for name, data := range map[string][]byte{
		"one long list":        parquetFile(t, []list{{make([]int64, 20_000_000)}}),
		"one text many times":  parquetFile(t, []repeated{{names}}),
		"list in small groups": parquetFile(t, make([]list, 3_000_000)),
	} {
		used, err := allocated(t, "a.parquet", forge(t, data))
		if !errors.Is(err, ErrTooLarge) || used > 700 {
			t.Errorf("%s: %d KB took %d MB, %v", name, len(data)>>10, used, err)
		}
	}
}

func TestParquetCompressions(t *testing.T) {
	type row struct {
		Service string  `parquet:"service"`
		Cost    float64 `parquet:"cost"`
	}
	rows := []row{{"SQL", 1.5}, {"Jobs", 2}}
	for name, codec := range map[string]parquet.WriterOption{
		"none": parquet.Compression(&parquet.Uncompressed), "snappy": parquet.Compression(&parquet.Snappy),
		"gzip": parquet.Compression(&parquet.Gzip), "zstd": parquet.Compression(&parquet.Zstd),
	} {
		for _, version := range []int{1, 2} {
			ds, err := NewStore().Add("s", "a.parquet", parquetFile(t, rows, codec, parquet.DataPageVersion(version)))
			if err != nil || ds.RowCount != 2 || Text(ds.Rows[0]["service"]) != "SQL" || ds.Rows[1]["cost"] != 2.0 {
				t.Errorf("%s, version %d: %+v, %v", name, version, ds, err)
			}
		}
	}
	if _, err := NewStore().Add("s", "a.parquet", parquetFile(t, rows, parquet.Compression(&parquet.Brotli))); !errors.Is(err, errParquetCodec) {
		t.Errorf("brotli: %v", err)
	}
}

func TestDamagedFilesAreErrors(t *testing.T) {
	good := parquetFile(t, []struct{ A, B int64 }{{1, 2}, {3, 4}})
	for i := range good {
		bad := bytes.Clone(good)
		bad[i] ^= 0xff
		_, _ = NewStore().Add("s", "a.parquet", bad) // must return
	}
}

// workbook replaces one part of a small workbook.
func workbook(t *testing.T, part, content string) []byte {
	t.Helper()
	f := excelize.NewFile()
	_ = f.SetCellValue("Sheet1", "A1", "a")
	var b, out bytes.Buffer
	if err := f.Write(&b); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(&out)
	for _, old := range z.File {
		if old.Name != part {
			r, _ := old.Open()
			to, _ := w.Create(old.Name)
			_, _ = io.Copy(to, r)
		}
	}
	to, _ := w.Create(part)
	_, _ = io.WriteString(to, content)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestWorkbookPartsCannotFillMemory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	const ns = ` xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`
	sheet := func(rows string) []byte {
		return workbook(t, "xl/worksheets/sheet1.xml", "<worksheet"+ns+"<sheetData>"+rows+"</sheetData></worksheet>")
	}
	for name, data := range map[string][]byte{
		"styles":      workbook(t, "xl/styles.xml", "<styleSheet"+ns+"<cellXfs>"+strings.Repeat("<xf/>", 4<<20)+"</cellXfs></styleSheet>"),
		"texts":       workbook(t, "xl/sharedStrings.xml", "<sst"+ns+strings.Repeat("<si/>", 1<<20)+"</sst>"),
		"unzip":       workbook(t, "xl/worksheets/sheet2.xml", strings.Repeat(" ", 101<<20)),
		"one row":     workbook(t, "xl/worksheets/sheet1.xml", "<worksheet"+ns+`<sheetData><row r="1">`+strings.Repeat("<c/>", 1<<20)+"</row></sheetData></worksheet>"),
		"rich text":   sheet(`<row r="1"><c r="A1" t="inlineStr"><is>` + strings.Repeat("<r/>", 1<<20) + "</is></c></row>"),
		"comment":     sheet(`<row r="1"><c r="A1" t="inlineStr"><is><!--</c>-->` + strings.Repeat("<r/>", 1<<20) + "</is></c></row>"),
		"UTF-16":      workbook(t, "xl/worksheets/sheet1.xml", "\xff\xfe<\x00w\x00"),
		"many texts":  workbook(t, "xl/sharedStrings.xml", "<sst"+ns+strings.Repeat("<si/>", maxTexts+1)+"</sst>"),
		"long format": workbook(t, "xl/styles.xml", "<styleSheet"+ns+`<numFmts><numFmt numFmtId="200" formatCode="`+strings.Repeat("0;", maxTag)+`"/></numFmts></styleSheet>`),
	} {
		if used, err := allocated(t, "a.xlsx", data); err == nil || used > 900 {
			t.Errorf("%s: %d KB took %d MB, %v", name, len(data)>>10, used, err)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Errorf("%d temporary files stay", len(left))
	}
}

func TestHeadersCount(t *testing.T) {
	ds, err := NewStore().Add("s", "a.csv", []byte("cost,cost,team\n1,2,web\n"))
	if err != nil || strings.Join(ds.Columns, "|") != "cost|cost (2)|team" || ds.Rows[0]["cost"] != 1.0 || ds.Rows[0]["cost (2)"] != 2.0 {
		t.Errorf("repeated names: %+v, %v", ds, err)
	}
	repeated := strings.Repeat("a,", maxColumns-1) + "a\n" + strings.Repeat("1\n", 5000)
	if _, err := NewStore().Add("s", "a.csv", []byte(repeated)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("empty cells of repeated names must count: %v", err)
	}
	long := strings.Repeat("x", maxName+1)
	for name, data := range map[string]string{"a.csv": long + "\n1\n", "a.json": `[{"` + long + `":1}]`} {
		if _, err := NewStore().Add("s", name, []byte(data)); err == nil {
			t.Errorf("%s: a very long column name must be refused", name)
		}
	}
	ds, err = NewStore().Add("s", strings.Repeat("ж", 500)+".csv", []byte("a\n1\n"))
	if err == nil && len(ds.Filename) > maxName {
		t.Errorf("the file name has %d bytes", len(ds.Filename))
	}
}

func TestAnswersAreShort(t *testing.T) {
	s := NewStore()
	ds, err := s.Add("s", "a.csv", []byte("text\n"+strings.Repeat(strings.Repeat("z", 100_000)+"\n", 200)))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"schema", "query"} {
		out, err := s.Query("s", QueryInput{FileID: ds.ID, Mode: mode, Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(out)
		if len(raw) > 2*maxOutput || out.ReturnedRowCount != len(out.Rows) || out.MatchedRowCount != 200 {
			t.Errorf("%s: %d KB, %d of %d rows", mode, len(raw)>>10, len(out.Rows), out.MatchedRowCount)
		}
	}
	if got, _ := s.Get("s", ds.ID); len(got.Rows[0]["text"].(string)) != 100_000 {
		t.Error("the stored rows must stay whole")
	}
}

func TestIDsKeepTheirDigits(t *testing.T) {
	s := NewStore()
	ds, err := s.Add("s", "a.csv", []byte("id,cost\n1234567890123456,1\n12345678901,2\n0042,4\n12345678901234567890,8\n12345678901,16\n"))
	if err != nil {
		t.Fatal(err)
	}
	sum := []Aggregation{{Column: "cost", Op: "sum", Alias: "total"}}
	for id, want := range map[string]float64{"1234567890123456": 1, "12345678901": 18, "0042": 4, "12345678901234567890": 8} {
		out, err := s.Query("s", QueryInput{FileID: ds.ID, Filters: []Filter{{"id", "eq", id}}, Aggregations: sum})
		if err != nil || len(out.Rows) != 1 || out.Rows[0]["total"] != want {
			t.Errorf("%s: %+v, %v; want %v", id, out, err, want)
		}
	}
	out, err := s.Query("s", QueryInput{FileID: ds.ID, Filters: []Filter{{"cost", "eq", "16.00"}}})
	if err != nil || len(out.Rows) != 1 {
		t.Errorf("equal numbers with another spelling: %+v, %v", out, err)
	}
}

func TestOrdinaryWorkbooksPassTheChecks(t *testing.T) {
	const ns = ` xmlns:x="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`
	var rows strings.Builder
	rows.WriteString(`<x:row r="1"><x:c r="A1" t="inlineStr"><x:is><x:t>cost</x:t></x:is></x:c></x:row>`)
	for range 5000 {
		rows.WriteString(`<x:row><x:c><x:v>2</x:v></x:c><x:c/></x:row>`)
	}
	data := workbook(t, "xl/worksheets/sheet1.xml", "<x:worksheet"+ns+"<x:sheetData>"+rows.String()+"</x:sheetData><x:mergeCells>"+strings.Repeat("<x:mergeCell/>", 2*maxCellTags)+"</x:mergeCells></x:worksheet>")
	if err := checkWorkbook(data); err != nil {
		t.Error(err)
	}
	f := excelize.NewFile()
	long := strings.Repeat("費", 32000)
	_ = f.SetSheetRow("Sheet1", "A1", &[]any{"text"})
	_ = f.SetSheetRow("Sheet1", "A2", &[]any{long})
	var b bytes.Buffer
	if err := f.Write(&b); err != nil {
		t.Fatal(err)
	}
	if ds, err := NewStore().Add("s", "a.xlsx", b.Bytes()); err != nil || ds.Rows[0]["text"] != long {
		t.Errorf("a full cell must be read: %v", err)
	}
}

func TestLongLinesAndNumbers(t *testing.T) {
	if used, err := allocated(t, "a.csv", []byte("a\n"+strings.Repeat(",", 10<<20)+"\n")); err == nil || used > 50 {
		t.Errorf("a line of commas took %d MB, %v", used, err)
	}
	if _, err := NewStore().Add("s", "a.csv", []byte("a,b\n\""+strings.Repeat("x,", 50*maxColumns)+"\",1\n")); err != nil {
		t.Errorf("commas inside quotes are text: %v", err)
	}
	if _, ok := Number("$" + strings.Repeat("1", maxNumber)); ok {
		t.Error("a very long number is text")
	}
}
