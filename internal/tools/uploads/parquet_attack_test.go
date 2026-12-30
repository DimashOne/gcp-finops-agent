package uploads

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := thrift.Marshal(new(thrift.CompactProtocol), v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// withPages puts hand-made pages into every one of the given row groups of a file with one column. All
// row groups use the same pages.
func withPages(t *testing.T, row any, pages []byte, dictionary, groups int, rows int64) []byte {
	t.Helper()
	var small []byte
	switch row := row.(type) {
	case string:
		small = parquetFile(t, []struct{ Name string }{{row}}, parquet.Compression(&parquet.Uncompressed))
	case int64:
		small = parquetFile(t, []struct{ N int64 }{{row}}, parquet.Compression(&parquet.Uncompressed))
	}
	size := int(binary.LittleEndian.Uint32(small[len(small)-8:]))
	var meta format.FileMetaData
	if err := thrift.Unmarshal(new(thrift.CompactProtocol), small[len(small)-8-size:len(small)-8], &meta); err != nil {
		t.Fatal(err)
	}
	chunk := format.ColumnChunk{MetaData: meta.RowGroups[0].Columns[0].MetaData}
	chunk.MetaData.Statistics, chunk.MetaData.EncodingStats = format.Statistics{}, nil
	chunk.MetaData.NumValues = rows
	chunk.MetaData.DataPageOffset = int64(4 + dictionary)
	if dictionary > 0 {
		chunk.MetaData.DictionaryPageOffset = 4
	}
	chunk.MetaData.TotalCompressedSize = int64(len(pages))
	meta.NumRows, meta.RowGroups = rows, nil
	for i := range groups {
		meta.RowGroups = append(meta.RowGroups, format.RowGroup{Columns: []format.ColumnChunk{chunk}, NumRows: rows, Ordinal: int16(i)})
	}
	footer := marshal(t, &meta)
	out := append(append([]byte("PAR1"), pages...), footer...)
	return append(binary.LittleEndian.AppendUint32(out, uint32(len(footer))), "PAR1"...)
}

func page(t *testing.T, header format.PageHeader, body []byte) []byte {
	t.Helper()
	header.CompressedPageSize, header.UncompressedPageSize = int32(len(body)), int32(len(body))
	return append(marshal(t, &header), body...)
}

func dataPage(values int, encoding format.Encoding) (h format.PageHeader) {
	h.Type = format.DataPage
	h.DataPageHeader.Valid = true
	h.DataPageHeader.V = format.DataPageHeader{NumValues: int32(values), Encoding: encoding, DefinitionLevelEncoding: format.RLE, RepetitionLevelEncoding: format.RLE}
	return h
}

// samePrefix encodes n equal texts, each one as "the same as the text before".
func samePrefix(t *testing.T, n, length int) []byte {
	t.Helper()
	prefix, suffix := make([]int32, n), make([]int32, n)
	for i := range prefix {
		prefix[i] = int32(length)
	}
	prefix[0], suffix[0] = 0, int32(length)
	a, err := parquet.DeltaBinaryPacked.EncodeInt32(nil, prefix)
	if err != nil {
		t.Fatal(err)
	}
	b, err := parquet.DeltaBinaryPacked.EncodeInt32(nil, suffix)
	if err != nil {
		t.Fatal(err)
	}
	return append(append(bytes.Clone(a), b...), bytes.Repeat([]byte("x"), length)...)
}

// The files below take from 0.4 to 2 GB when a check is missing.
func TestForgedParquetPages(t *testing.T) {
	const n, length = 8000, 64 << 10
	texts := samePrefix(t, n, length)

	twoHeaders := dataPage(1, format.Plain)
	twoHeaders.Type = format.DataPageV2
	twoHeaders.DataPageHeaderV2.Valid = true
	twoHeaders.DataPageHeaderV2.V = format.DataPageHeaderV2{NumValues: n, NumRows: n, Encoding: format.DeltaByteArray}

	var dictionary format.PageHeader
	dictionary.Type = format.DictionaryPage
	dictionary.DictionaryPageHeader.Valid = true
	dictionary.DictionaryPageHeader.V = format.DictionaryPageHeader{NumValues: n, Encoding: format.DeltaByteArray}
	dictPage := page(t, dictionary, texts)
	dictFile := append(bytes.Clone(dictPage), page(t, dataPage(1, format.RLEDictionary), []byte{1, 2, 0})...)

	// The body says 100 million values and the header says one.
	const block, values = 65536, 100_000_000
	count := binary.AppendUvarint(binary.AppendUvarint(binary.AppendUvarint(nil, block), 1), values)
	count = append(append(count, 0), make([]byte, 2*(values/block+1))...)

	// A list of three-byte columns.
	footer := binary.AppendUvarint([]byte{0x15, 2, 0x19, 0x1c, 0x48, 1, 'r', 0, 0x16, 0, 0x19, 0x1c, 0x19, 0xfc}, 1_000_000)
	footer = append(append(footer, bytes.Repeat([]byte{0x26, 0, 0}, 1_000_000)...), 0x16, 0, 0x16, 0, 0, 0)
	wide := binary.LittleEndian.AppendUint32(append([]byte("PAR1"), footer...), uint32(len(footer)))

	empty := marshal(t, &format.PageHeader{Type: format.IndexPage})
	for name, data := range map[string][]byte{
		"two headers":     withPages(t, "x", page(t, twoHeaders, texts), 0, 1, n),
		"dictionary":      withPages(t, "x", dictFile, len(dictPage), 1, 1),
		"count of texts":  withPages(t, "x", page(t, dataPage(1, format.DeltaLengthByteArray), count), 0, 1, 1),
		"count of ints":   withPages(t, int64(1), page(t, dataPage(1, format.DeltaBinaryPacked), count), 0, 1, 1),
		"footer":          append(wide, "PAR1"...),
		"shared pages":    withPages(t, "x", bytes.Repeat(empty, 20_000), 0, 2000, 1),
		"negative values": withPages(t, "x", page(t, dataPage(-1, format.Plain), nil), 0, 1, 1),
	} {
		if used, err := allocated(t, "a.parquet", data); err == nil || used > 100 {
			t.Errorf("%s: %d KB took %d MB, %v", name, len(data)>>10, used, err)
		}
	}
}

func TestParquetUnsignedNumbersAndUUID(t *testing.T) {
	type row struct {
		Small uint32
		Large uint64
		ID    [16]byte `parquet:",uuid"`
	}
	ds, err := NewStore().Add("s", "a.parquet", parquetFile(t, []row{{5, 7, [16]byte{0: 0xab, 15: 1}}, {6, 1<<64 - 1, [16]byte{}}}))
	if err != nil {
		t.Fatal(err)
	}
	if r := ds.Rows; r[0]["Small"] != int64(5) || r[0]["Large"] != int64(7) || r[1]["Large"] != "18446744073709551615" || r[0]["ID"] != "ab000000-0000-0000-0000-000000000001" {
		t.Errorf("got %v", r)
	}
}
