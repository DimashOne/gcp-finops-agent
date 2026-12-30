package uploads

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"time"

	"github.com/klauspost/compress/snappy"
	"github.com/klauspost/compress/zstd"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

var errParquetCodec = errors.New("this Parquet file uses a rare compression or encoding; save it with Snappy, Gzip or Zstandard compression, or as CSV")

var errDamagedParquet = errors.New("the Parquet file is damaged")

// The library unpacks the footer in full, and its entries take up to 200 times more memory.
const maxFooter = 512 << 10

func parseParquet(data []byte) ([]string, table, error) {
	var t table
	unpacked := 2 * maxFileMemory
	var codecs []compress.Codec
	for _, c := range []format.CompressionCodec{format.Snappy, format.Gzip, format.LZO, format.Brotli, format.Lz4, format.Zstd, format.Lz4Raw} {
		codecs = append(codecs, limitedCodec{c, &unpacked})
	}
	if n := len(data); n >= 8 && binary.LittleEndian.Uint32(data[n-8:]) > maxFooter {
		return nil, t, ErrTooLarge
	}
	pf, err := parquet.OpenFile(bytes.NewReader(data), int64(len(data)), parquet.FileCompressionCodecs(codecs...))
	if err != nil {
		return nil, t, err
	}
	fields := pf.Schema().Fields()
	cols := make([]string, len(fields))
	for i, f := range fields {
		cols[i] = f.Name()
	}
	if err := checkColumns(cols); err != nil {
		return nil, t, err
	}
	if err := checkPages(data, pf); err != nil {
		return nil, t, err
	}

	reader := parquet.NewReader(pf)
	defer reader.Close()
	rows := make([]parquet.Row, 1)
	for {
		n, err := reader.ReadRows(rows)
		if n == 0 {
			if err == io.EOF {
				return cols, t, nil
			}
			return nil, t, cmp.Or(err, io.ErrNoProgress)
		}
		// One value of the dictionary can repeat many times in a row, so check before the copy.
		size := 0
		for _, v := range rows[0] {
			size += cellMemory
			if k := v.Kind(); k == parquet.ByteArray || k == parquet.FixedLenByteArray {
				size += len(v.ByteArray())
			}
		}
		if t.memory+size > maxFileMemory {
			return nil, t, ErrTooLarge
		}
		m := make(map[string]any, len(cols))
		if err := pf.Schema().Reconstruct(&m, rows[0]); err != nil {
			return nil, t, err
		}
		for _, f := range fields {
			m[f.Name()] = plainValue(m[f.Name()], f)
		}
		if err := t.add(m); err != nil {
			return nil, t, err
		}
	}
}

// plainValue turns the types of Parquet into the ones that the other formats give: text, numbers and
// dates as text. A nil node means that the type is not known.
func plainValue(v any, node parquet.Node) any {
	switch x := v.(type) {
	case nil:
		return nil
	case *big.Float: // DECIMAL
		f, _ := x.Float64()
		return f
	case float32:
		f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(x), 'g', -1, 32), 64) // 0.1 stays 0.1
		return f
	case []byte:
		return plainValue(string(x), node)
	case string:
		if node != nil && node.Leaf() && len(x) == 16 && isUUID(node.Type()) {
			return fmt.Sprintf("%x-%x-%x-%x-%x", x[:4], x[4:6], x[6:8], x[8:10], x[10:])
		}
	case deprecated.Int96: // the old timestamp: nanoseconds of the day, then the Julian day
		const unixEpoch = 2440588
		return dateTime(time.Unix((int64(x[2])-unixEpoch)*86400, int64(x[1])<<32|int64(x[0])))
	case uint32:
		return int64(x)
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x)
		}
		return strconv.FormatUint(x, 10)
	case int32:
		if node != nil && node.Leaf() && isDate(node.Type()) {
			return time.Unix(int64(x)*86400, 0).UTC().Format(time.DateOnly)
		}
	case int64:
		if node != nil && node.Leaf() {
			if at, ok := timestamp(x, node.Type()); ok {
				return dateTime(at)
			}
		}
	case []any:
		for i := range x {
			x[i] = plainValue(x[i], itemNode(node, 0))
		}
	case map[string]any:
		for name := range x {
			x[name] = plainValue(x[name], fieldNode(node, name))
		}
	default:
		if p := reflect.ValueOf(v); p.Kind() == reflect.Pointer {
			if p.IsNil() {
				return nil
			}
			return plainValue(p.Elem().Interface(), node)
		}
	}
	return v
}

func dateTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func isUUID(t parquet.Type) bool {
	logical := t.LogicalType()
	if logical == nil {
		return false
	}
	_, ok := logical.Value.(*format.UUIDType)
	return ok
}

func isDate(t parquet.Type) bool {
	if logical := t.LogicalType(); logical != nil {
		_, ok := logical.Value.(*format.DateType)
		return ok
	}
	converted := t.ConvertedType()
	return converted != nil && *converted == deprecated.Date
}

func timestamp(n int64, t parquet.Type) (time.Time, bool) {
	if logical := t.LogicalType(); logical != nil {
		if ts, ok := logical.Value.(*format.TimestampType); ok {
			switch ts.Unit.Value.(type) {
			case *format.MilliSeconds:
				return time.UnixMilli(n), true
			case *format.MicroSeconds:
				return time.UnixMicro(n), true
			case *format.NanoSeconds:
				return time.Unix(0, n), true
			}
		}
		return time.Time{}, false
	}
	if converted := t.ConvertedType(); converted != nil {
		switch *converted {
		case deprecated.TimestampMillis:
			return time.UnixMilli(n), true
		case deprecated.TimestampMicros:
			return time.UnixMicro(n), true
		}
	}
	return time.Time{}, false
}

// itemNode is the type inside a LIST (index 0) or of the values of a MAP (index 1): both wrap a
// repeated group.
func itemNode(node parquet.Node, index int) parquet.Node {
	if node == nil || node.Leaf() || len(node.Fields()) != 1 {
		return nil
	}
	group := node.Fields()[0]
	if group.Leaf() || len(group.Fields()) <= index {
		return nil
	}
	return group.Fields()[index]
}

func fieldNode(node parquet.Node, name string) parquet.Node {
	if node == nil || node.Leaf() {
		return nil
	}
	for _, f := range node.Fields() {
		if f.Name() == name {
			return f
		}
	}
	return itemNode(node, 1)
}

// checkPages adds up the sizes in the page headers before anything is unpacked. Repeated values compress
// to almost nothing, and the totals at the end of the file can be wrong.
func checkPages(data []byte, pf *parquet.File) error {
	meta, leaves := pf.Metadata(), leafColumns(pf.Root())
	var values, size, scanned int64
	for _, group := range meta.RowGroups {
		for i, column := range group.Columns {
			chunk := column.MetaData
			start := chunk.DataPageOffset
			if chunk.DictionaryPageOffset != 0 {
				start = chunk.DictionaryPageOffset
			}
			length := chunk.TotalCompressedSize
			if start < 0 || length < 0 || start > int64(len(data)) || length > int64(len(data))-start {
				return errDamagedParquet
			}
			// Chunks do not overlap in a real file, and scanning one part many times takes long.
			if scanned += length; scanned > int64(len(data)) {
				return errDamagedParquet
			}
			pages := bytes.NewReader(data[start : start+length])
			headers := thrift.NewDecoder(new(thrift.CompactProtocol).NewReader(pages))
			for pages.Len() > 0 {
				var header format.PageHeader
				if err := headers.Decode(&header); err != nil {
					break // the reader stops here too
				}
				var count int32
				var encoding format.Encoding
				switch header.Type { // the reader goes by the type too
				case format.DataPage:
					count, encoding = header.DataPageHeader.V.NumValues, header.DataPageHeader.V.Encoding
				case format.DataPageV2:
					count, encoding = header.DataPageHeaderV2.V.NumValues, header.DataPageHeaderV2.V.Encoding
				case format.DictionaryPage:
					count, encoding = header.DictionaryPageHeader.V.NumValues, header.DictionaryPageHeader.V.Encoding
				}
				if encoding == format.DeltaByteArray || header.Type == format.DictionaryPage && encoding != format.Plain && encoding != format.PlainDictionary {
					return errParquetCodec
				}
				if count < 0 {
					return errDamagedParquet
				}
				values += int64(count)
				size += int64(header.UncompressedPageSize)
				if values*cellMemory > maxFileMemory || size > maxFileMemory {
					return ErrTooLarge
				}
				if header.CompressedPageSize < 0 || header.UncompressedPageSize < 0 || int64(header.CompressedPageSize) > int64(pages.Len()) {
					return errDamagedParquet
				}
				if encoding == format.DeltaLengthByteArray || encoding == format.DeltaBinaryPacked {
					at := int(start+length) - pages.Len()
					body := data[at : at+int(header.CompressedPageSize)]
					if n, err := deltaCount(body, &header, chunk.Codec, leaves[i]); err != nil || n > uint64(count) {
						return cmp.Or(err, errDamagedParquet)
					}
				}
				if _, err := pages.Seek(int64(header.CompressedPageSize), io.SeekCurrent); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func leafColumns(c *parquet.Column) []*parquet.Column {
	if c.Leaf() {
		return []*parquet.Column{c}
	}
	var out []*parquet.Column
	for _, child := range c.Columns() {
		out = append(out, leafColumns(child)...)
	}
	return out
}

// deltaCount reads how many values a delta page holds. The decoder trusts it, not the page header.
func deltaCount(body []byte, h *format.PageHeader, codec format.CompressionCodec, c *parquet.Column) (uint64, error) {
	packed := true
	if h.Type == format.DataPageV2 {
		v := h.DataPageHeaderV2.V
		skip := int64(v.RepetitionLevelsByteLength) + int64(v.DefinitionLevelsByteLength)
		if v.RepetitionLevelsByteLength < 0 || v.DefinitionLevelsByteLength < 0 || skip > int64(len(body)) {
			return 0, errDamagedParquet
		}
		body = body[skip:]
		packed = !v.IsCompressed.Valid || v.IsCompressed.V
	}
	if packed && codec != format.Uncompressed {
		left := maxFileMemory
		var err error
		if body, err = (limitedCodec{codec, &left}).unpack(nil, body); err != nil {
			return 0, err
		}
	}
	if h.Type == format.DataPage {
		for _, level := range []int{c.MaxRepetitionLevel(), c.MaxDefinitionLevel()} {
			if level == 0 {
				continue
			}
			if len(body) < 4 || uint64(binary.LittleEndian.Uint32(body)) > uint64(len(body)-4) {
				return 0, errDamagedParquet
			}
			body = body[4+binary.LittleEndian.Uint32(body):]
		}
	}
	if len(body) == 0 {
		return 0, nil
	}
	var n uint64
	for range 3 { // block size, small blocks, values
		var size int
		if n, size = binary.Uvarint(body); size <= 0 {
			return 0, errDamagedParquet
		}
		body = body[size:]
	}
	return n, nil
}

// limitedCodec unpacks pages up to a total size, because a page can be larger than its header says.
type limitedCodec struct {
	codec format.CompressionCodec
	left  *int
}

func (c limitedCodec) String() string                            { return c.codec.String() }
func (c limitedCodec) CompressionCodec() format.CompressionCodec { return c.codec }
func (c limitedCodec) Encode(_, _ []byte) ([]byte, error)        { return nil, errors.ErrUnsupported }

func (c limitedCodec) Decode(dst, src []byte) ([]byte, error) {
	out, err := c.unpack(dst, src)
	if *c.left -= len(out); err == nil && *c.left < 0 {
		err = ErrTooLarge
	}
	return out, err
}

func (c limitedCodec) unpack(dst, src []byte) ([]byte, error) {
	switch c.codec {
	case format.Snappy:
		if n, err := snappy.DecodedLen(src); err != nil || n > *c.left {
			return nil, cmp.Or(err, ErrTooLarge)
		}
		return snappy.Decode(dst, src)
	case format.Gzip:
		r, err := gzip.NewReader(bytes.NewReader(src))
		if err != nil {
			return nil, err
		}
		buf := bytes.NewBuffer(dst[:0])
		_, err = io.Copy(buf, io.LimitReader(r, int64(*c.left)+1))
		return buf.Bytes(), err
	case format.Zstd:
		d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(max(*c.left, 1))))
		if err != nil {
			return nil, err
		}
		defer d.Close()
		out, err := d.DecodeAll(src, dst[:0])
		if errors.Is(err, zstd.ErrDecoderSizeExceeded) || errors.Is(err, zstd.ErrWindowSizeExceeded) {
			err = ErrTooLarge
		}
		return out, err
	}
	return nil, fmt.Errorf("%w (%s)", errParquetCodec, c.codec)
}
