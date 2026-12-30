package uploads

import (
	"errors"
	"time"
)

// A small file can describe a huge table, so the limits apply to the parsed rows, not to the file.
// Sizes are estimates of what the rows take in memory.
const (
	maxFileMemory  = 192 << 20
	maxTotalMemory = 384 << 20 // for all users together
	maxColumns     = 1000
	maxJSONRow     = 1 << 20
	datasetTTL     = 24 * time.Hour

	maxParseTime = 10 * time.Second
	maxQueryList = 20 // filters, group columns or aggregations in one query

	maxName   = 256 // bytes in a file or column name
	maxCell   = 1 << 10
	maxOutput = 128 << 10 // bytes in one answer to the model

	maxWorkbook     = 100 << 20 // unpacked
	maxWorkbookPart = 2 << 20   // styles and other parts without rows

	maxTexts    = 1_000_000
	maxCellTags = 10_000
	maxTag      = 64 << 10
	maxTagText  = 256 << 10 // a cell holds up to 32,767 characters

	maxNumber = 64 // bytes in a number written as text

	fileMemory = 4 << 10
	mapMemory  = 320 // a row or a nested object
	cellMemory = 80
)

// ErrTooLarge means the parsed table would take too much memory.
var ErrTooLarge = errors.New("the table is too large; keep only the needed columns and days, or use the BigQuery export")

// table collects parsed rows until the memory limit.
type table struct {
	rows   []map[string]any
	memory int
}

func (t *table) add(row map[string]any) error {
	t.memory += valueMemory(row)
	if t.memory > maxFileMemory {
		return ErrTooLarge
	}
	t.rows = append(t.rows, row)
	return nil
}

func valueMemory(v any) int {
	switch x := v.(type) {
	case string:
		return len(x)
	case []byte:
		return len(x)
	case []string:
		n := 0
		for _, item := range x {
			n += cellMemory + len(item)
		}
		return n
	case []any:
		n := 0
		for _, item := range x {
			n += cellMemory + valueMemory(item)
		}
		return n
	case map[string]any:
		n := mapMemory
		for k, item := range x {
			n += cellMemory + len(k) + valueMemory(item)
		}
		return n
	}
	return 0
}

// makeRoom drops expired tables, then the oldest table of whoever uses the most memory, until size
// more bytes fit. This way a user with many files does not push out the files of others. Hold s.mu.
func (s *Store) makeRoom(owner string, size int) {
	total := size
	used := map[string]int{owner: size}
	for id, ds := range s.datasets {
		if time.Since(ds.UploadedAt) > datasetTTL {
			delete(s.datasets, id)
			continue
		}
		total += ds.memory
		used[ds.owner] += ds.memory
	}
	for total > maxTotalMemory {
		var oldest *Dataset
		for _, ds := range s.datasets {
			if oldest == nil || used[ds.owner] > used[oldest.owner] ||
				used[ds.owner] == used[oldest.owner] && ds.UploadedAt.Before(oldest.UploadedAt) {
				oldest = ds
			}
		}
		if oldest == nil {
			return
		}
		total -= oldest.memory
		used[oldest.owner] -= oldest.memory
		delete(s.datasets, oldest.ID)
	}
}
