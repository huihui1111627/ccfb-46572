package engine

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"aqengine/internal/engine/stats"
)

// Packed sample record for the sales table: 6 i64 + 3 f64 = 72 bytes.
// Columns kept are exactly those referenced by filters, group-bys and measures
// (id is dropped; the sample does not need it).
var salesSampleFields = []Field{
	{ColYear, KindI64}, {ColTown, KindI64}, {ColCat, KindI64}, {ColProd, KindI64},
	{ColSupplier, KindI64}, {ColMonth, KindI64},
	{ColQty, KindI64}, {ColAmount, KindF64}, {ColCost, KindF64},
}

// Inbound packed record: 6 i64 + 1 f64 = 56 bytes.
var inboundSampleFields = []Field{
	{ColInYear, KindI64}, {ColInTown, KindI64}, {ColInProd, KindI64},
	{ColInSupplier, KindI64}, {ColInMonth, KindI64}, {ColInQty, KindI64},
	{ColInCost, KindF64},
}

const (
	salesRecSize   = 9 * 8
	inboundRecSize = 7 * 8
)

// Exported aliases for the CLI and web layers.
var (
	SalesSampleFields   = salesSampleFields
	InboundSampleFields = inboundSampleFields
)

const (
	SalesRecSize   = salesRecSize
	InboundRecSize = inboundRecSize
)

// SampleRow is a Row view onto one packed record inside a mmap.
type SampleRow struct {
	buf    []byte
	offMap map[int]int
}

func (r *SampleRow) Bind(buf []byte, offMap map[int]int) { r.buf, r.offMap = buf, offMap }

func (r *SampleRow) I64(colID int) int64 {
	off := r.offMap[colID]
	return *(*int64)(unsafe.Pointer(&r.buf[off]))
}

func (r *SampleRow) F64(colID int) float64 {
	off := r.offMap[colID]
	return *(*float64)(unsafe.Pointer(&r.buf[off]))
}

func buildOffMap(fields []Field) map[int]int {
	m := make(map[int]int, len(fields))
	off := 0
	for _, f := range fields {
		m[f.ColID] = off
		off += 8
	}
	return m
}

// stratumInfo is the per-stratum header persisted in the index file.
type stratumInfo struct {
	N         int64 `json:"n"`         // population size of the stratum
	K         int   `json:"k"`         // current sample size (<= cap)
	Cap       int   `json:"cap"`       // allocated slots
	DataStart int64 `json:"data_start"` // offset in the packed data file
}

// sampleIndex is the JSON index beside the packed data file.
type sampleIndex struct {
	Table    string         `json:"table"`
	RecSize  int            `json:"rec_size"`
	Fields   []Field        `json:"fields"`
	Strata   []*stratumInfo `json:"strata"`
	TotalN   int64          `json:"total_n"`
}

// SampleStore is a stratified reservoir sample: one reservoir per
// (year, town) stratum. Each reservoir file region holds a *random permutation*
// of the sampled rows, so any prefix is itself a uniform SRS of that size —
// this is what makes progressive refinement (requirement 6) statistically valid.
type SampleStore struct {
	dir     string
	table   string
	recSize int
	fields  []Field
	offMap  map[int]int
	idx     sampleIndex
	mu      sync.Mutex
	data    []byte // whole packed data file, mmapped
	dataF   *mmappedFile
}

func samplePaths(dir string) (string, string) {
	return filepath.Join(dir, "samples.bin"), filepath.Join(dir, "samples.idx.json")
}

// CreateOrOpenSampleStore opens an existing store or creates an empty one.
func CreateOrOpenSampleStore(dir, table string, recSize int, fields []Field) (*SampleStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	binPath, idxPath := samplePaths(dir)
	s := &SampleStore{dir: dir, table: table, recSize: recSize, fields: fields, offMap: buildOffMap(fields)}
	if raw, err := os.ReadFile(idxPath); err == nil {
		if err := json.Unmarshal(raw, &s.idx); err != nil {
			return nil, err
		}
		if len(s.idx.Strata) != NumStrata {
			return nil, fmt.Errorf("sample index strata mismatch: %d", len(s.idx.Strata))
		}
		mf, err := mmapFile(binPath)
		if err != nil {
			return nil, err
		}
		s.dataF = mf
		s.data = mf.data
		return s, nil
	}
	// fresh, empty store: create the files so later opens mmap them
	s.idx = sampleIndex{Table: table, RecSize: recSize, Fields: fields, Strata: make([]*stratumInfo, NumStrata)}
	for i := range s.idx.Strata {
		s.idx.Strata[i] = &stratumInfo{}
	}
	if err := s.flushIndex(); err != nil {
		return nil, err
	}
	if err := os.WriteFile(binPath, []byte{}, 0o644); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SampleStore) flushIndex() error {
	_, idxPath := samplePaths(s.dir)
	raw, err := json.MarshalIndent(&s.idx, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(idxPath, raw, 0o644)
}

// Close releases the mmap.
func (s *SampleStore) Close() {
	if s.dataF != nil {
		s.dataF.close()
	}
}

// rowCount returns the population total.
func (s *SampleStore) rowCount() int64 { return s.idx.TotalN }

// stratumN returns the population size of a stratum.
func (s *SampleStore) stratumN(h int) int64 { return s.idx.Strata[h].N }

// sampleSize returns the reservoir size of a stratum.
func (s *SampleStore) sampleSize(h int) int { return s.idx.Strata[h].K }

// totalSampleSize is the sum of reservoir sizes (the largest read the engine
// can do without touching the raw fact table).
func (s *SampleStore) totalSampleSize() int {
	k := 0
	for _, st := range s.idx.Strata {
		k += st.K
	}
	return k
}

// row returns one sampled record as a reusable Row.
func (s *SampleStore) row(h, j int, r *SampleRow) {
	st := s.idx.Strata[h]
	off := st.DataStart + int64(j*s.recSize)
	r.Bind(s.data[off:off+int64(s.recSize)], s.offMap)
}

// reservoirAppender rebuilds the packed data file to absorb newly ingested
// rows. Reservoir merging per stratum (Vitter R on the union of the old
// reservoir and the delta):
//
//	old K rows are themselves a uniform sample of the old N; combined with the
//	delta rows, Vitter's algorithm over the whole union gives a uniform sample
//	of the new N. The result is then randomly permuted so prefixes stay SRS.
//
// The merge runs under one lock; ingest is an administrative operation, not a
// hot query path.
type deltaBatch struct {
	h   int
	buf [][]byte // packed records of newly ingested rows
}

// MergeIngest applies delta batches and persists the new reservoirs.
// deltas maps stratum -> packed records; newN maps stratum -> new population N.
//
// Exact SRS-WOR merge. Two cases per stratum:
//
//  1. The cap grows: the old reservoir never discarded anything (cap doubles
//     before population exceeds it), so old reservoir + delta IS the whole
//     population — ordinary Vitter R over the union is exact.
//  2. The cap stays: the old reservoir represents N_old rows while only k_old
//     of them are in hand. The number X of old-population rows in the new SRS
//     follows a hypergeometric distribution (k_new draws, N_old "successes" in
//     N_new). Draw X, take a uniform subsample of X from the old reservoir and
//     k_new-X from the delta. Both halves are uniform, so the union is an
//     exact SRS of the new population.
//
// The final reservoir is Fisher-Yates shuffled, so every prefix is itself a
// uniform SRS (the property progressive refinement relies on).
func (s *SampleStore) MergeIngest(deltas map[int][][]byte, newN map[int]int64, rng *stats.SplitMix64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// 1. build new per-stratum reservoirs in memory
	type built struct {
		recs [][]byte
		cap  int
	}
	builtStrata := make([]built, NumStrata)
	var totalSlots int64
	for h := 0; h < NumStrata; h++ {
		st := s.idx.Strata[h]
		delta := deltas[h]
		if len(delta) == 0 && st.N == newN[h] {
			// unchanged: carry existing records straight over
			recs := make([][]byte, st.K)
			for j := 0; j < st.K; j++ {
				off := st.DataStart + int64(j*s.recSize)
				recs[j] = append([]byte(nil), s.data[off:off+int64(s.recSize)]...)
			}
			builtStrata[h] = built{recs: recs, cap: st.Cap}
			totalSlots += int64(st.Cap)
			continue
		}

		oldRecs := make([][]byte, st.K)
		for j := 0; j < st.K; j++ {
			off := st.DataStart + int64(j*s.recSize)
			oldRecs[j] = append([]byte(nil), s.data[off:off+int64(s.recSize)]...)
		}

		// target cap: keep the old cap but double if the grown population needs it
		cap0 := st.Cap
		if cap0 == 0 {
			cap0 = 64
		}
		grew := false
		for int64(cap0) < newN[h] && cap0 < maxReservoirCap {
			cap0 *= 2
			grew = true
		}
		if cap0 > maxReservoirCap {
			cap0 = maxReservoirCap
		}
		kNew := int(cap0)
		if int64(kNew) > newN[h] {
			kNew = int(newN[h])
		}

		lrng := stats.NewSplitMix64(rng.Uint64())
		var res [][]byte
		switch {
		case grew || st.N == int64(st.K):
			// case 1: nothing was ever discarded, union == whole population
			stream := make([][]byte, 0, len(oldRecs)+len(delta))
			stream = append(stream, oldRecs...)
			stream = append(stream, delta...)
			if len(stream) <= kNew {
				res = stream
			} else {
				res = make([][]byte, kNew)
				copy(res, stream[:kNew])
				for i := kNew; i < len(stream); i++ {
					j := lrng.Intn(i + 1)
					if j < kNew {
						res[j] = stream[i]
					}
				}
			}
		default:
			// case 2: hypergeometric merge
			x := drawHypergeometric(lrng, kNew, int(newN[h]), int(st.N))
			if x > len(oldRecs) {
				x = len(oldRecs)
			}
			y := kNew - x
			if y > len(delta) {
				// can only happen if delta smaller than expected (it never is:
				// every new row is handed in); clamp and make up from old
				y = len(delta)
				x = kNew - y
			}
			res = make([][]byte, 0, kNew)
			res = append(res, uniformSubsample(lrng, oldRecs, x)...)
			res = append(res, uniformSubsample(lrng, delta, y)...)
		}

		// Fisher-Yates so every prefix is a uniform SRS
		for i := len(res) - 1; i > 0; i-- {
			j := lrng.Intn(i + 1)
			res[i], res[j] = res[j], res[i]
		}
		builtStrata[h] = built{recs: res, cap: cap0}
		totalSlots += int64(cap0)
	}

	// 2. rewrite the packed data file in one pass
	binPath, _ := samplePaths(s.dir)
	f, err := os.Create(binPath + ".tmp")
	if err != nil {
		return err
	}
	var newStrata []*stratumInfo
	var cursor int64
	var totalN int64
	for h := 0; h < NumStrata; h++ {
		b := builtStrata[h]
		info := &stratumInfo{N: newN[h], K: len(b.recs), Cap: b.cap, DataStart: cursor}
		for _, rec := range b.recs {
			if _, err := f.Write(rec); err != nil {
				f.Close()
				return err
			}
			cursor += int64(s.recSize)
		}
		newStrata = append(newStrata, info)
		totalN += newN[h]
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(binPath+".tmp", binPath); err != nil {
		return err
	}

	// 3. swap mmap + index atomically
	if s.dataF != nil {
		s.dataF.close()
	}
	mf, err := mmapFile(binPath)
	if err != nil {
		return err
	}
	s.dataF, s.data = mf, mf.data
	s.idx.Strata = newStrata
	s.idx.TotalN = totalN
	return s.flushIndex()
}

// maxReservoirCap bounds one stratum's reservoir so the precomputed sample
// stays small (a stratum is one (year,town), populations max out in the low
// millions; 65k records * 72 bytes ~= 4.6MB per stratum worst case).
const maxReservoirCap = 1 << 16

// BuildFromTable builds reservoirs by scanning the full fact table once.
// yearCol/townCol are the global column ids of the stratum dimensions.
// rngSeed makes the build deterministic.
func (s *SampleStore) BuildFromTable(t *Table, yearCol, townCol int, rngSeed uint64, progress func(done, total int64)) error {
	// per-stratum reservoir + local rng
	res := make([][][]byte, NumStrata)
	lrng := make([]*stats.SplitMix64, NumStrata)
	for h := range res {
		lrng[h] = stats.NewSplitMix64(rngSeed ^ (uint64(h) * 0x9e3779b97f4a7c15))
	}
	counts := make([]int64, NumStrata)

	row := &ShardRow{}
	buf := make([]byte, s.recSize)
	var done int64
	for _, sh := range t.Shards {
		for i := 0; i < int(sh.rows); i++ {
			row.Bind(sh, i)
			year := int(row.I64(yearCol))
			town := int(row.I64(townCol))
			h := StratumID(year, town)
			counts[h]++
			packRecord(row, s.fields, buf)
			cap0 := reservoirCapFor(counts[h])
			if len(res[h]) < cap0 {
				res[h] = append(res[h], append([]byte(nil), buf...))
			} else {
				j := lrng[h].Intn(int(counts[h]))
				if j < cap0 {
					res[h][j] = append([]byte(nil), buf...)
				}
			}
			done++
			if progress != nil && done&((1<<18)-1) == 0 {
				progress(done, t.Meta.Rows)
			}
		}
	}
	if progress != nil {
		progress(done, t.Meta.Rows)
	}

	// shuffle, then write
	shrng := stats.NewSplitMix64(rngSeed ^ 0xdeadbeef)
	deltas := map[int][][]byte{}
	newN := map[int]int64{}
	for h := 0; h < NumStrata; h++ {
		for i := len(res[h]) - 1; i > 0; i-- {
			j := shrng.Intn(i + 1)
			res[h][i], res[h][j] = res[h][j], res[h][i]
		}
		deltas[h] = res[h]
		newN[h] = counts[h]
	}
	return s.replaceAll(deltas, newN, stats.NewSplitMix64(rngSeed^0x5555))
}

// replaceAll writes per-stratum reservoirs as-is, ignoring any previously
// stored population. Used by full-table builds where deltas already represent
// a complete reservoir of newN (not an increment on top of the old sample).
func (s *SampleStore) replaceAll(recs map[int][][]byte, newN map[int]int64, rng *stats.SplitMix64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	type built struct {
		recs [][]byte
		cap  int
	}
	builtStrata := make([]built, NumStrata)
	var cursor, totalN int64
	for h := 0; h < NumStrata; h++ {
		r := recs[h]
		cap0 := reservoirCapFor(newN[h])
		if len(r) > cap0 {
			cap0 = len(r)
		}
		builtStrata[h] = built{recs: r, cap: cap0}
		cursor += int64(len(r)) * int64(s.recSize)
		totalN += newN[h]
	}

	binPath, _ := samplePaths(s.dir)
	f, err := os.Create(binPath + ".tmp")
	if err != nil {
		return err
	}
	cursor = 0
	newStrata := make([]*stratumInfo, NumStrata)
	for h := 0; h < NumStrata; h++ {
		b := builtStrata[h]
		info := &stratumInfo{N: newN[h], K: len(b.recs), Cap: b.cap, DataStart: cursor}
		for _, rec := range b.recs {
			if _, err := f.Write(rec); err != nil {
				f.Close()
				return err
			}
			cursor += int64(s.recSize)
		}
		newStrata[h] = info
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(binPath+".tmp", binPath); err != nil {
		return err
	}
	if s.dataF != nil {
		s.dataF.close()
	}
	mf, err := mmapFile(binPath)
	if err != nil {
		return err
	}
	s.dataF, s.data = mf, mf.data
	s.idx.Strata = newStrata
	s.idx.TotalN = totalN
	return s.flushIndex()
}

// reservoirCapFor returns the doubling cap currently in force for a stratum
// population of n.
func reservoirCapFor(n int64) int {
	c := 64
	for int64(c) < n && c < maxReservoirCap {
		c *= 2
	}
	return c
}

// drawHypergeometric returns X when drawing k without replacement from a
// population of N containing K "successes". The sequential urn formulation is
// exact: at draw i the conditional success probability is (K-x)/(N-i).
func drawHypergeometric(rng *stats.SplitMix64, k, n, kPop int) int {
	x := 0
	remK := kPop
	for i := 0; i < k; i++ {
		p := float64(remK) / float64(n-i)
		if rng.Float64() < p {
			x++
			remK--
		}
	}
	return x
}

// uniformSubsample returns m records chosen uniformly without replacement.
func uniformSubsample(rng *stats.SplitMix64, src [][]byte, m int) [][]byte {
	if m > len(src) {
		m = len(src)
	}
	if m == len(src) {
		out := make([][]byte, len(src))
		copy(out, src)
		return out
	}
	// partial Fisher-Yates on a copy of indices
	idx := make([]int, len(src))
	for i := range idx {
		idx[i] = i
	}
	for i := 0; i < m; i++ {
		j := i + rng.Intn(len(src)-i)
		idx[i], idx[j] = idx[j], idx[i]
	}
	out := make([][]byte, m)
	for i := 0; i < m; i++ {
		out[i] = src[idx[i]]
	}
	return out
}

// packRecord serializes the fields of a Row into buf (length recSize).
func packRecord(r Row, fields []Field, buf []byte) {
	off := 0
	for _, f := range fields {
		switch f.Kind {
		case KindI64:
			binary.LittleEndian.PutUint64(buf[off:], uint64(r.I64(f.ColID)))
		case KindF64:
			v := r.F64(f.ColID)
			binary.LittleEndian.PutUint64(buf[off:], *(*uint64)(unsafe.Pointer(&v)))
		}
		off += 8
	}
}
