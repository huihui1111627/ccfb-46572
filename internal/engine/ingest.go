package engine

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"

	"aqengine/internal/engine/stats"
)

// TableAppender appends rows to an existing columnar table without rewriting
// it: it opens the last shard's column files in append mode (creating a new
// shard when the last one is full) and finally rewrites the manifest.
type TableAppender struct {
	dir       string
	meta      tableMeta
	shard     int
	shardRows int64
	shardCap  int64
	writers   map[int]*bufio.Writer
	files     map[int]*os.File
	added     int64
}

// OpenTableAppender opens a table for append.
func OpenTableAppender(dir string, shardCap int64) (*TableAppender, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "table.json"))
	if err != nil {
		return nil, err
	}
	var meta tableMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	a := &TableAppender{dir: dir, meta: meta, shardCap: shardCap, writers: map[int]*bufio.Writer{}, files: map[int]*os.File{}}
	if len(meta.Shards) == 0 {
		a.shard = 0
	} else {
		a.shard = len(meta.Shards) - 1
		a.shardRows = meta.Shards[a.shard]
	}
	if a.shardRows >= shardCap {
		if err := a.rotate(); err != nil {
			return nil, err
		}
	} else {
		if err := a.openExisting(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

func (a *TableAppender) openExisting() error {
	for _, fld := range a.meta.Fields {
		p := filepath.Join(a.dir, colFileName(a.shard, fld.ColID))
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		a.files[fld.ColID] = f
		a.writers[fld.ColID] = bufio.NewWriterSize(f, 1<<20)
	}
	return nil
}

func (a *TableAppender) rotate() error {
	for _, w := range a.writers {
		if err := w.Flush(); err != nil {
			return err
		}
	}
	for _, f := range a.files {
		f.Close()
	}
	a.writers = map[int]*bufio.Writer{}
	a.files = map[int]*os.File{}
	a.shard++
	a.shardRows = 0
	for _, fld := range a.meta.Fields {
		p := filepath.Join(a.dir, colFileName(a.shard, fld.ColID))
		f, err := os.Create(p)
		if err != nil {
			return err
		}
		a.files[fld.ColID] = f
		a.writers[fld.ColID] = bufio.NewWriterSize(f, 1<<20)
	}
	return nil
}

func (a *TableAppender) AppendI64(colID int, v int64) {
	var b [8]byte
	putI64(b[:], v)
	a.writers[colID].Write(b[:])
}

func (a *TableAppender) AppendF64(colID int, v float64) {
	var b [8]byte
	putF64(b[:], v)
	a.writers[colID].Write(b[:])
}

// RowComplete finalizes one appended row.
func (a *TableAppender) RowComplete() error {
	a.added++
	a.meta.Rows++
	a.shardRows++
	if a.shardRows >= a.shardCap {
		// record this shard's final size and open a fresh one
		if a.shard < len(a.meta.Shards) {
			a.meta.Shards[a.shard] = a.shardRows
		} else {
			a.meta.Shards = append(a.meta.Shards, a.shardRows)
		}
		return a.rotate()
	}
	return nil
}

// Close flushes, updates shard sizes and rewrites the manifest.
func (a *TableAppender) Close() error {
	for _, w := range a.writers {
		if err := w.Flush(); err != nil {
			return err
		}
	}
	for _, f := range a.files {
		f.Close()
	}
	if a.shardRows > 0 || a.added == 0 {
		if a.shard < len(a.meta.Shards) {
			a.meta.Shards[a.shard] = a.shardRows
		} else {
			a.meta.Shards = append(a.meta.Shards, a.shardRows)
		}
	}
	raw, err := json.MarshalIndent(&a.meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(a.dir, "table.json"), raw, 0o644)
}

// Added returns how many rows were appended.
func (a *TableAppender) Added() int64 { return a.added }

// ---- sample ingest ----

// IngestRow is one newly arriving sales row in engine column order (the same
// fields as salesSampleFields).
type IngestRow struct {
	Year, Town, Cat, Prod, Supplier, Month int64
	Qty                                    int64
	Amount, Cost                           float64
}

func (r *IngestRow) I64(colID int) int64 {
	switch colID {
	case ColYear:
		return r.Year
	case ColTown:
		return r.Town
	case ColCat:
		return r.Cat
	case ColProd:
		return r.Prod
	case ColSupplier:
		return r.Supplier
	case ColMonth:
		return r.Month
	case ColQty:
		return r.Qty
	}
	return 0
}

func (r *IngestRow) F64(colID int) float64 {
	switch colID {
	case ColAmount:
		return r.Amount
	case ColCost:
		return r.Cost
	}
	return 0
}

// IngestSales appends rows to the sales table and merges them into the
// stratified reservoirs. Requirement 4: afterwards every stratum still holds
// an exact SRS of its (grown) population, so confidence intervals keep the
// same nominal coverage — the guarantees do not weaken as data arrives.
//
// The merge math is documented on SampleStore.MergeIngest.
func (e *Engine) IngestSales(rows []*IngestRow, seed uint64) (int64, error) {
	ap, err := OpenTableAppender(e.Dir+"/sales", 1_000_000)
	if err != nil {
		return 0, err
	}
	deltas := map[int][][]byte{}
	newN := map[int]int64{}
	for h := 0; h < NumStrata; h++ {
		newN[h] = e.salesSample.stratumN(h)
	}
	buf := make([]byte, salesRecSize)
	for _, r := range rows {
		ap.AppendI64(ColID, e.salesTbl.Meta.Rows+ap.Added()+1)
		ap.AppendI64(ColYear, r.Year)
		ap.AppendI64(ColTown, r.Town)
		ap.AppendI64(ColCat, r.Cat)
		ap.AppendI64(ColProd, r.Prod)
		ap.AppendI64(ColSupplier, r.Supplier)
		ap.AppendI64(ColMonth, r.Month)
		ap.AppendI64(ColDay, 1)
		ap.AppendI64(ColQty, r.Qty)
		ap.AppendF64(ColAmount, r.Amount)
		ap.AppendF64(ColCost, r.Cost)
		if err := ap.RowComplete(); err != nil {
			return 0, err
		}
		h := StratumID(int(r.Year), int(r.Town))
		newN[h]++
		packRecord(r, salesSampleFields, buf)
		deltas[h] = append(deltas[h], append([]byte(nil), buf...))
	}
	if err := ap.Close(); err != nil {
		return 0, err
	}
	rng := stats.NewSplitMix64(seed)
	if err := e.salesSample.MergeIngest(deltas, newN, rng); err != nil {
		return 0, err
	}
	// reopen the fact table so later exact scans see the new rows
	e.salesTbl.Close()
	t, err := OpenTable(e.Dir + "/sales")
	if err != nil {
		return 0, err
	}
	e.salesTbl = t
	return ap.Added(), nil
}

// StratumSizes returns the (population N, sample k) per stratum, for the UI.
func (s *SampleStore) StratumSizes() []StratumSize {
	out := make([]StratumSize, NumStrata)
	for h, st := range s.idx.Strata {
		out[h] = StratumSize{H: h, N: st.N, K: st.K}
	}
	return out
}

// StratumSize is one stratum's population/sample sizes.
type StratumSize struct {
	H int   `json:"h"`
	N int64 `json:"n"`
	K int   `json:"k"`
}
