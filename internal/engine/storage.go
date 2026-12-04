package engine

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"
)

// Field describes one on-disk column of a table (global column id + kind).
type Field struct {
	ColID int     `json:"col_id"`
	Kind  ColKind `json:"kind"`
}

// tableMeta is the JSON manifest of an on-disk columnar table.
type tableMeta struct {
	Name   string  `json:"name"`
	Fields []Field `json:"fields"`
	Shards []int64 `json:"shards"` // row count per shard
	Rows   int64   `json:"rows"`
}

// Shard is one horizontal partition of a table with one mmap per column.
type Shard struct {
	index int
	rows  int64
	files map[int]*mmappedFile
}

func (s *Shard) Rows() int64 { return s.rows }

// I64 reads an int64 column value (all stored values are 8 bytes, little-endian;
// arm64/x86 are little-endian so a direct pointer cast is safe and fast).
func (s *Shard) I64(colID, rowIdx int) int64 {
	m := s.files[colID]
	off := int64(rowIdx) * 8
	return *(*int64)(unsafe.Pointer(&m.data[off]))
}

// F64 reads a float64 column value.
func (s *Shard) F64(colID, rowIdx int) float64 {
	m := s.files[colID]
	off := int64(rowIdx) * 8
	return *(*float64)(unsafe.Pointer(&m.data[off]))
}

// Table is an opened columnar table.
type Table struct {
	Meta   tableMeta
	dir    string
	Shards []*Shard
	// fieldsByID maps global column id -> its position in Meta.Fields.
	fieldsByID map[int]int
}

func colFileName(shardIdx, colID int) string {
	return fmt.Sprintf("shard%04d.%d.col", shardIdx, colID)
}

// OpenTable reads the manifest and mmaps every column of every shard.
func OpenTable(dir string) (*Table, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "table.json"))
	if err != nil {
		return nil, err
	}
	var meta tableMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	t := &Table{Meta: meta, dir: dir, fieldsByID: map[int]int{}}
	for i, f := range meta.Fields {
		t.fieldsByID[f.ColID] = i
	}
	for si, n := range meta.Shards {
		sh := &Shard{index: si, rows: n, files: map[int]*mmappedFile{}}
		for _, f := range meta.Fields {
			m, err := mmapFile(filepath.Join(dir, colFileName(si, f.ColID)))
			if err != nil {
				return nil, fmt.Errorf("table %s shard %d col %d: %w", meta.Name, si, f.ColID, err)
			}
			sh.files[f.ColID] = m
		}
		t.Shards = append(t.Shards, sh)
	}
	return t, nil
}

func (t *Table) Close() {
	for _, s := range t.Shards {
		for _, m := range s.files {
			m.close()
		}
	}
}

// Has reports whether the table stores the given global column.
func (t *Table) Has(colID int) bool { _, ok := t.fieldsByID[colID]; return ok }

// ShardRow is a Row view onto one row of a mmapped columnar shard.
type ShardRow struct {
	sh  *Shard
	idx int
}

func (r *ShardRow) Bind(sh *Shard, idx int) { r.sh, r.idx = sh, idx }

func (r *ShardRow) I64(colID int) int64 { return r.sh.I64(colID, r.idx) }
func (r *ShardRow) F64(colID int) float64 { return r.sh.F64(colID, r.idx) }

// ---- writer (used by the generator) ----

// TableWriter writes a columnar table shard by shard.
type TableWriter struct {
	dir    string
	meta   tableMeta
	shard  int
	rows   int64
	shardRows int64
	writers map[int]*bufio.Writer
	files   map[int]*os.File
}

func NewTableWriter(dir, name string, fields []Field) (*TableWriter, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	tw := &TableWriter{dir: dir, meta: tableMeta{Name: name, Fields: fields}, writers: map[int]*bufio.Writer{}, files: map[int]*os.File{}}
	if err := tw.openShard(0); err != nil {
		return nil, err
	}
	return tw, nil
}

func (tw *TableWriter) openShard(idx int) error {
	for _, w := range tw.writers {
		if err := w.Flush(); err != nil {
			return err
		}
	}
	for _, f := range tw.files {
		f.Close()
	}
	tw.writers = map[int]*bufio.Writer{}
	tw.files = map[int]*os.File{}
	tw.shard = idx
	tw.shardRows = 0
	for _, fld := range tw.meta.Fields {
		p := filepath.Join(tw.dir, colFileName(idx, fld.ColID))
		f, err := os.Create(p)
		if err != nil {
			return err
		}
		tw.files[fld.ColID] = f
		tw.writers[fld.ColID] = bufio.NewWriterSize(f, 1<<20)
	}
	return nil
}

// AppendI64 appends one int64 column value.
func (tw *TableWriter) AppendI64(colID int, v int64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(v))
	tw.writers[colID].Write(b[:])
}

// AppendF64 appends one float64 column value.
func (tw *TableWriter) AppendF64(colID int, v float64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], *(*uint64)(unsafe.Pointer(&v)))
	tw.writers[colID].Write(b[:])
}

// RowComplete closes the current row; it rotates to a new shard at shardRows.
func (tw *TableWriter) RowComplete(shardRows int64) error {
	tw.rows++
	tw.shardRows++
	if tw.shardRows >= shardRows {
		tw.meta.Shards = append(tw.meta.Shards, tw.shardRows)
		if err := tw.openShard(tw.shard + 1); err != nil {
			return err
		}
	}
	return nil
}

// Close flushes everything and writes the manifest. A partially-filled final
// shard is kept as its own shard.
func (tw *TableWriter) Close() error {
	if tw.shardRows > 0 {
		tw.meta.Shards = append(tw.meta.Shards, tw.shardRows)
	}
	for _, w := range tw.writers {
		if err := w.Flush(); err != nil {
			return err
		}
	}
	for _, f := range tw.files {
		f.Close()
	}
	tw.meta.Rows = tw.rows
	raw, err := json.MarshalIndent(&tw.meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(tw.dir, "table.json"), raw, 0o644)
}

// Rows returns the number of rows written so far.
func (tw *TableWriter) Rows() int64 { return tw.rows }

func putI64(b []byte, v int64) {
	binary.LittleEndian.PutUint64(b, uint64(v))
}

func putF64(b []byte, v float64) {
	binary.LittleEndian.PutUint64(b, *(*uint64)(unsafe.Pointer(&v)))
}
