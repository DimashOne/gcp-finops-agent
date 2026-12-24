package uploads

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/xuri/excelize/v2"
)

func TestSmallFilesCannotFillMemory(t *testing.T) {
	names := make([]string, maxColumns)
	for i := range names {
		names[i] = fmt.Sprint("c", i)
	}
	wide := strings.Join(names, ",") + "\n" + strings.Repeat("1\n", 20000)
	type row struct{ A, B int64 }
	var pq bytes.Buffer
	w := parquet.NewGenericWriter[row](&pq, parquet.Compression(&parquet.Zstd))
	if _, err := w.Write(make([]row, 2_000_000)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"wide.csv":    []byte(wide),
		"many.json":   []byte("[" + strings.Repeat("{},", 1_000_000) + "{}]"),
		"row.json":    []byte(`[{"a":[` + strings.Repeat("1,", 1<<20) + `1]}]`),
		"rle.parquet": pq.Bytes(),
	} {
		if _, err := NewStore().Add("s", name, data); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s (%d KB): got %v", name, len(data)>>10, err)
		}
	}
	f := excelize.NewFile()
	_ = f.SetCellValue("Sheet1", "A1", "x")
	_ = f.SetCellValue("Sheet1", "XFD1", "x")
	var xlsx bytes.Buffer
	if err := f.Write(&xlsx); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore().Add("s", "wide.xlsx", xlsx.Bytes()); err == nil {
		t.Error("16,384 columns must be rejected")
	}
}

// The estimate must not be far below what the rows really take.
func TestMemoryEstimateIsHonest(t *testing.T) {
	var b strings.Builder
	b.WriteString("date,project,service,cost\n")
	for i := range 60000 {
		fmt.Fprintf(&b, "2026-11-%02d,project-%d,service-%d,%d.5\n", i%28+1, i%50, i%20, i)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	ds, err := NewStore().Add("s", "a.csv", []byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	used := int(after.HeapAlloc) - int(before.HeapAlloc)
	t.Logf("%d rows: estimate %d MB, heap %d MB", ds.RowCount, ds.memory>>20, used>>20)
	if ds.memory*3/2 < used {
		t.Errorf("estimate %d is too low for %d bytes", ds.memory, used)
	}
	runtime.KeepAlive(ds)
}

func TestOldestFilesMakeRoom(t *testing.T) {
	s := NewStore()
	first, _ := s.Add("a", "1.csv", []byte("x\n1\n"))
	first.memory = maxTotalMemory - 10
	second, err := s.Add("b", "2.csv", []byte("x\n1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("a", first.ID); ok {
		t.Error("the oldest file must go")
	}
	if _, ok := s.Get("b", second.ID); !ok {
		t.Error("the new file must stay")
	}
}

func TestJSONForms(t *testing.T) {
	for _, in := range []string{`[{"a":1},{"b":2}]`, "{\"a\":1}\n\n{\"b\":2}\n"} {
		ds, err := NewStore().Add("s", "x.json", []byte(in))
		if err != nil || ds.RowCount != 2 || len(ds.Columns) != 2 {
			t.Errorf("%q: %+v, %v", in, ds, err)
		}
	}
	for _, bad := range []string{`[{"a":1}`, `[{"a":1}] x`, `{"a":1} ]`} {
		if _, err := NewStore().Add("s", "x.json", []byte(bad)); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestHeavyUserLosesOwnFilesFirst(t *testing.T) {
	s := NewStore()
	add := func(owner, session string) *Dataset {
		ds, err := s.AddFor(owner, session, "a.csv", []byte("x\n1\n"))
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	alice := add("alice", "a1")
	one, two := add("bob", "b1"), add("bob", "b2")
	one.memory, two.memory = maxTotalMemory/2, maxTotalMemory/2
	add("bob", "b3")
	if _, ok := s.Get("a1", alice.ID); !ok {
		t.Error("another user's file must stay")
	}
	if _, ok := s.Get("b1", one.ID); ok {
		t.Error("the oldest file of the heavy user must go")
	}
	if _, ok := s.Get("b2", two.ID); !ok {
		t.Error("one file is enough")
	}
}

func TestNestedObjectsCountInFull(t *testing.T) {
	row := strings.Repeat(`{"a":`, 5000) + "1" + strings.Repeat("}", 5000)
	data := []byte(strings.Repeat(row+"\n", 200))
	if _, err := NewStore().Add("s", "deep.json", data); !errors.Is(err, ErrTooLarge) {
		t.Errorf("%d MB: got %v", len(data)>>20, err)
	}
}

func TestWideDataRowIsRejected(t *testing.T) {
	f := excelize.NewFile()
	_ = f.SetCellValue("Sheet1", "A1", "x")
	_ = f.SetCellValue("Sheet1", "XFD2", "x")
	var b bytes.Buffer
	if err := f.Write(&b); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore().Add("s", "wide.xlsx", b.Bytes()); err == nil {
		t.Error("a row with 16,384 cells must be rejected")
	}
}

func TestQueryListsAreLimited(t *testing.T) {
	s := NewStore()
	ds, _ := s.Add("s", "a.csv", []byte("x\n1\n"))
	if _, err := s.Query("s", QueryInput{FileID: ds.ID, Aggregations: make([]Aggregation, maxQueryList+1)}); err == nil {
		t.Error("too many aggregations must be rejected")
	}
}
