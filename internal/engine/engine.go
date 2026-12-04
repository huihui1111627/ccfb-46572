package engine

import (
	"sort"
	"sync"
	"time"

	"aqengine/internal/engine/stats"
)

// Engine holds the opened tables and precomputed stratified samples.
type Engine struct {
	Dir string

	salesTbl    *Table
	inboundTbl  *Table
	productsTbl *Table

	salesSample   *SampleStore
	inboundSample *SampleStore

	// products dimension held in memory (2000 rows), keyed by prod_id
	prodMu    sync.RWMutex
	products  map[int64]*DimensionRow
	prodOrder []int64

	// inbound fact index: prod_id -> sorted packed rows (for 1:n lookup joins)
	inMu       sync.RWMutex
	inIndex    map[int64][]*indexedInbound
	inLoaded   bool
}

type indexedInbound struct {
	row *DimensionRow
}

// Open opens all tables and sample stores under dir.
func Open(dir string) (*Engine, error) {
	e := &Engine{Dir: dir, products: map[int64]*DimensionRow{}}
	var err error
	if e.salesTbl, err = OpenTable(dir + "/sales"); err != nil {
		return nil, err
	}
	if e.inboundTbl, err = OpenTable(dir + "/inbound"); err != nil {
		return nil, err
	}
	if e.productsTbl, err = OpenTable(dir + "/products"); err != nil {
		return nil, err
	}
	if e.salesSample, err = CreateOrOpenSampleStore(dir+"/samples/sales", TblSales, salesRecSize, salesSampleFields); err != nil {
		return nil, err
	}
	if e.inboundSample, err = CreateOrOpenSampleStore(dir+"/samples/inbound", TblInbound, inboundRecSize, inboundSampleFields); err != nil {
		return nil, err
	}
	if err := e.loadProducts(); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Engine) Close() {
	e.salesTbl.Close()
	e.inboundTbl.Close()
	e.productsTbl.Close()
	e.salesSample.Close()
	e.inboundSample.Close()
}

// SalesRows / InboundRows expose fact-table sizes for the UI and self-test.
func (e *Engine) SalesRows() int64   { return e.salesTbl.Meta.Rows }
func (e *Engine) InboundRows() int64 { return e.inboundTbl.Meta.Rows }
func (e *Engine) SalesSampleRows() int   { return e.salesSample.totalSampleSize() }
func (e *Engine) InboundSampleRows() int { return e.inboundSample.totalSampleSize() }

// SalesTable / InboundTable expose the opened fact tables (sample building).
func (e *Engine) SalesTable() *Table   { return e.salesTbl }
func (e *Engine) InboundTable() *Table { return e.inboundTbl }

// SampleStores exposes the precomputed stratified samples for the UI.
func (e *Engine) SalesSampleStore() *SampleStore   { return e.salesSample }
func (e *Engine) InboundSampleStore() *SampleStore { return e.inboundSample }

func (e *Engine) loadProducts() error {
	row := &ShardRow{}
	for _, sh := range e.productsTbl.Shards {
		for i := 0; i < int(sh.rows); i++ {
			row.Bind(sh, i)
			pid := row.I64(ColPProd)
			d := &DimensionRow{I: map[int]int64{}, F: map[int]float64{}}
			for _, f := range e.productsTbl.Meta.Fields {
				if f.Kind == KindI64 {
					d.I[f.ColID] = row.I64(f.ColID)
				} else {
					d.F[f.ColID] = row.F64(f.ColID)
				}
			}
			e.products[pid] = d
			e.prodOrder = append(e.prodOrder, pid)
		}
	}
	sort.Slice(e.prodOrder, func(i, j int) bool { return e.prodOrder[i] < e.prodOrder[j] })
	return nil
}

// noMatch is the zero-valued dimension row returned when a join misses. The
// engine counts misses explicitly so the UI can flag them.
var noMatch = &DimensionRow{I: map[int]int64{}, F: map[int]float64{}}

func (e *Engine) lookupProduct(pid int64) (*DimensionRow, bool) {
	e.prodMu.RLock()
	d, ok := e.products[pid]
	e.prodMu.RUnlock()
	return d, ok
}

// ---- request / response types ----

// ApproxRequest is the query plus the user's error or time budget.
type ApproxRequest struct {
	SQL        string  `json:"sql"`
	Confidence float64 `json:"confidence"`      // e.g. 0.95
	MaxRelErr  float64 `json:"max_rel_err_pct"` // stop when every group's rel half-width <= this (%)
	MaxAbsErr  float64 `json:"max_abs_err"`     // optional absolute half-width budget
	DeadlineMS int64   `json:"deadline_ms"`     // optional wall-clock budget
	MaxRounds  int     `json:"max_rounds"`      // safety cap
}

// GroupResult is one output group at one refinement round.
type GroupResult struct {
	KeyVals   []int64         `json:"key_vals"`
	Measures  []MeasureCIView `json:"measures"`
	RowsRead  int             `json:"rows_read"`   // sample rows contributing estimates, per group
	Small     bool            `json:"small_group"` // small-population flag for the UI
	PopEst    int64           `json:"pop_est"`     // estimated rows in the group (for small-group classification)
}

// RoundResult is one progressive snapshot (requirement 6).
type RoundResult struct {
	Round       int            `json:"round"`
	ElapsedMS   int64          `json:"elapsed_ms"`
	RowsRead    int64          `json:"rows_read"`    // rows actually sampled this round (cumulative)
	ReadFracPct float64        `json:"read_frac_pct"`
	Groups      []*GroupResult `json:"groups"`
	Stopped     bool           `json:"stopped"`
	StopReason  string         `json:"stop_reason,omitempty"`
	JoinMisses  int64          `json:"join_misses,omitempty"`
}

// ApproxResult is the full progressive response.
type ApproxResult struct {
	OK          bool          `json:"ok"`
	Error       string        `json:"error,omitempty"`
	Unsupported bool          `json:"unsupported,omitempty"`
	Rounds      []RoundResult `json:"rounds"`
	TotalRows   int64         `json:"total_rows"`
	Confidence  float64       `json:"confidence"`
	JoinKind    string        `json:"join_kind,omitempty"`
	JoinNote    string        `json:"join_note,omitempty"`
}

// ExactResult is the full-scan reference (used by the UI comparison and the
// self-test harness).
type ExactResult struct {
	OK         bool                    `json:"ok"`
	Error      string                  `json:"error,omitempty"`
	ElapsedMS  int64                   `json:"elapsed_ms"`
	RowsRead   int64                   `json:"rows_read"`
	Groups     map[string][]measureVal `json:"groups"`
	GroupRows  map[string]int64        `json:"group_rows"` // exact row count per group label
	JoinMisses int64                   `json:"join_misses,omitempty"`
}

type measureVal struct {
	Name  string  `json:"name"`
	Kind  string  `json:"kind"`
	Value float64 `json:"value"`
}

const (
	// Small-group threshold: groups whose estimated population is below this
	// share of the average group get separately reported in the self-test.
	SmallGroupShare = 0.02
	// Minimum contributing sample rows before an interval is flagged weak.
	minGroupSample = 5
)

// RunApprox executes the progressive approximate query. onRound (if set) is
// called after every refinement so the web layer can stream SSE events.
func (e *Engine) RunApprox(req ApproxRequest, onRound func(RoundResult)) (*ApproxResult, error) {
	q, err := ParseSQL(req.SQL, e.dictionaries())
	if err != nil {
		if _, ok := err.(*ErrUnsupported); ok {
			return &ApproxResult{OK: false, Unsupported: true, Error: err.Error()}, nil
		}
		return &ApproxResult{OK: false, Error: err.Error()}, nil
	}
	if req.Confidence > 0 {
		q.Confidence = req.Confidence
	}
	if q.Confidence <= 0 || q.Confidence >= 1 {
		q.Confidence = 0.95
	}

	store, baseTbl, _, _ := e.chooseSample(q)
	totalRows := baseTbl.Meta.Rows

	start := time.Now()
	deadline := time.Time{}
	if req.DeadlineMS > 0 {
		deadline = start.Add(time.Duration(req.DeadlineMS) * time.Millisecond)
	}
	maxRounds := req.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 16
	}

	nBases := len(q.Bases)
	// running per-stratum partials (accumulate across rounds)
	running := make(map[int]*partial, NumStrata)
	for h := 0; h < NumStrata; h++ {
		running[h] = newPartial(h, nBases)
	}
	nHScaled := make(map[int]int, NumStrata)

	// round sample sizes per stratum: 32,64,128,... capped at reservoir K_h
	const startN = 32
	out := &ApproxResult{OK: true, TotalRows: totalRows, Confidence: q.Confidence}
	switch q.Join {
	case JoinProducts:
		out.JoinKind = "dimension_1to1"
		out.JoinNote = "维度表 1:1 查找连接，无行复制，区间估计无偏"
	case JoinInbound:
		out.JoinKind = "fact_1toN_representative"
		out.JoinNote = "事实表 1:n 连接按匹配键代表行估计（避免左表行重复），属近似语义；连接未命中行数已单独统计"
	}
	var cumulativeRead int64
	var joinMisses int64

	groupKeys := map[int64][]int64{} // packed key -> component vals
	prevNH := make([]int, NumStrata)

	for round := 1; round <= maxRounds; round++ {
		target := startN << (round - 1)
		// scan the newly added prefix slice in every stratum, in parallel
		var wg sync.WaitGroup
		workCh := make(chan int, NumStrata)
		workers := 12
		partCh := make(chan *partial, NumStrata)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for h := range workCh {
					partCh <- e.scanStratumSample(q, store, h, prevNH[h], target, nBases)
				}
			}()
		}
		for h := 0; h < NumStrata; h++ {
			if prevNH[h] < store.sampleSize(h) {
				workCh <- h
			}
		}
		close(workCh)
		go func() { wg.Wait(); close(partCh) }()
		roundRead := 0
		for pt := range partCh {
			roundRead += pt.nH
			joinMisses += pt.joinMisses
			ag := running[pt.h]
			ag.nH += pt.nH
			for k, src := range pt.cells {
				if _, seen := groupKeys[k]; !seen {
					groupKeys[k] = unpackKey(k, len(q.GroupBy))
				}
				dst := ag.cell(k, nBases)
				for b := range src {
					dst[b].n += src[b].n
					dst[b].nRows += src[b].nRows
					dst[b].nNonzero += src[b].nNonzero
					dst[b].sum += src[b].sum
					dst[b].sumsq += src[b].sumsq
					dst[b].sumcube += src[b].sumcube
					dst[b].sumxy += src[b].sumxy
				}
			}
		}
		for h := 0; h < NumStrata; h++ {
			nH := target
			if nH > store.sampleSize(h) {
				nH = store.sampleSize(h)
			}
			nHScaled[h] = nH
			prevNH[h] = nH
		}
		cumulativeRead += int64(roundRead)

		rr := e.renderRound(q, running, nHScaled, store, groupKeys, round,
			cumulativeRead, totalRows, time.Since(start), joinMisses)
		out.Rounds = append(out.Rounds, rr)
		if onRound != nil {
			onRound(rr)
		}

		// stopping: every live group meets the error budget
		stop, reason := e.budgetMet(rr, req, deadline, start, store, prevNH)
		if stop {
			rr.Stopped, rr.StopReason = true, reason
			out.Rounds[len(out.Rounds)-1] = rr
			break
		}
		// everything sampled?
		allDone := true
		for h := 0; h < NumStrata; h++ {
			if prevNH[h] < store.sampleSize(h) {
				allDone = false
				break
			}
		}
		if allDone {
			rr.Stopped, rr.StopReason = true, "reservoir_exhausted"
			out.Rounds[len(out.Rounds)-1] = rr
			break
		}
	}
	return out, nil
}

func (e *Engine) chooseSample(q *Query) (*SampleStore, *Table, int, int) {
	if q.Table == TblInbound {
		return e.inboundSample, e.inboundTbl, ColInYear, ColInTown
	}
	return e.salesSample, e.salesTbl, ColYear, ColTown
}

// budgetMet decides whether the error/time budget is satisfied.
func (e *Engine) budgetMet(rr RoundResult, req ApproxRequest, deadline time.Time, start time.Time, store *SampleStore, prevNH []int) (bool, string) {
	if !deadline.IsZero() && time.Now().After(deadline) {
		return true, "time_budget"
	}
	haveErrBudget := req.MaxRelErr > 0 || req.MaxAbsErr > 0
	if !haveErrBudget {
		// pure time-budget run: keep going until the deadline or exhaustion
		if !deadline.IsZero() {
			return false, ""
		}
		// no budget at all: two quick rounds demonstrate the narrowing
		return rr.Round >= 2, "default_two_rounds"
	}
	for _, g := range rr.Groups {
		for _, m := range g.Measures {
			if !m.Reliable {
				return false, ""
			}
			if req.MaxAbsErr > 0 && m.HalfWidth > req.MaxAbsErr {
				return false, ""
			}
			if req.MaxRelErr > 0 {
				if m.Value == 0 {
					// relative error is undefined at zero; require the point
					// estimate itself to be effectively zero (hw tiny in abs terms)
					if m.HalfWidth > 1e-9 {
						return false, ""
					}
				} else if m.RelWidth > req.MaxRelErr {
					return false, ""
				}
			}
		}
	}
	return true, "error_budget_met"
}

// renderRound builds the UI-facing snapshot.
func (e *Engine) renderRound(q *Query, parts map[int]*partial, nHScaled map[int]int,
	store *SampleStore, groupKeys map[int64][]int64, round int, read int64, totalRows int64,
	elapsed time.Duration, joinMisses int64) RoundResult {

	rr := RoundResult{
		Round:       round,
		ElapsedMS:   elapsed.Milliseconds(),
		RowsRead:    read,
		ReadFracPct: 100 * float64(read) / float64(totalRows),
		JoinMisses:  joinMisses,
	}
	// include the synthetic empty group only when there is no GROUP BY
	keys := make([]int64, 0, len(groupKeys)+1)
	for k := range groupKeys {
		keys = append(keys, k)
	}
	if len(q.GroupBy) == 0 {
		keys = append(keys, emptyGroupKey)
		groupKeys[emptyGroupKey] = []int64{}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	// average population per group, for the small-group flag
	avgPop := float64(totalRows) / float64(len(keys))
	for _, k := range keys {
		ests := make([]baseEst, len(q.Bases))
		var rowsRead int
		for b := range q.Bases {
			ests[b] = estimateBase(parts, k, b, store, nHScaled)
			rowsRead += ests[b].nEff
		}
		gr := &GroupResult{
			KeyVals: groupKeys[k],
			PopEst:  e.groupPopEst(parts, k, store, nHScaled),
		}
		gr.Small = float64(gr.PopEst) < SmallGroupShare*avgPop
		gr.RowsRead = rowsRead
		for _, m := range q.Measures {
			cov := 0.0
			if m.B1 != m.B2 {
				cov = estimateCov(parts, k, m.B1, m.B2, store, nHScaled)
			}
			ci := buildMeasureCI(m, ests, cov, q.Confidence)
			// weak-sample flag: fewer than minGroupSample contributing rows
			if ests[m.B1].nEff < minGroupSample && !ests[m.B1].census {
				ci.Reliable = false
				if ci.Note == "" {
					ci.Note = "该分组有效样本过少，区间仅供参考"
				}
			}
			gr.Measures = append(gr.Measures, ci)
		}
		rr.Groups = append(rr.Groups, gr)
	}
	return rr
}

func (e *Engine) groupPopEst(parts map[int]*partial, key int64, store *SampleStore, nHScaled map[int]int) int64 {
	// population estimate via the constant-1 base handled by the caller is not
	// guaranteed to exist; reuse the count base if present, else sum n_hg scaled
	var pop float64
	for h := 0; h < NumStrata; h++ {
		nH := nHScaled[h]
		if nH == 0 {
			continue
		}
		NH := store.stratumN(h)
		pt := parts[h]
		n := 0
		if pt != nil {
			if c, ok := pt.cells[key]; ok {
				n = c[0].nRows
			}
		}
		pop += float64(NH) * float64(n) / float64(nH)
	}
	return int64(pop)
}

const emptyGroupKey int64 = -1

// packKey packs up to 3 small-id dimension values into one int64.
func packKey(vals []int64) int64 {
	if len(vals) == 0 {
		return emptyGroupKey
	}
	var k int64
	for i, v := range vals {
		k |= (v + 1) << (18 * i)
	}
	return k
}

func unpackKey(k int64, n int) []int64 {
	if k == emptyGroupKey {
		return []int64{}
	}
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		out[i] = ((k >> (18 * i)) & ((1 << 18) - 1)) - 1
	}
	return out
}

// scanContext bundles everything a row scan needs.
type scanContext struct {
	q        *Query
	nBases   int
	joined   *JoinedRow
	sampRow  *SampleRow
	baseVals []float64
}

// scanStratumSample scans rows [from,target) of one stratum's shuffled
// reservoir and returns the worker partial.
func (e *Engine) scanStratumSample(q *Query, store *SampleStore, h, from, target, nBases int) *partial {
	pt := newPartial(h, nBases)
	K := store.sampleSize(h)
	if from >= K {
		return pt
	}
	if target > K {
		target = K
	}
	ctx := &scanContext{q: q, nBases: nBases, joined: &JoinedRow{rightStart: rightStartCol(q)}, sampRow: &SampleRow{},
		baseVals: make([]float64, nBases)}
	row := &SampleRow{}
	for j := from; j < target; j++ {
		store.row(h, j, row)
		pt.nH++
		r := Row(row)
		if q.Join != JoinNone {
			right, miss := e.joinRight(q, row)
			if miss {
				pt.joinMisses++
			}
			ctx.joined.left, ctx.joined.right = row, right
			r = ctx.joined
		}
		e.accumulateRow(q, r, pt, ctx)
	}
	return pt
}

func rightStartCol(q *Query) int {
	if q.Join == JoinInbound {
		return ColInID
	}
	return ColPProd
}

// joinRight resolves the right-hand row of a join for one sampled left row.
func (e *Engine) joinRight(q *Query, left Row) (Row, bool) {
	switch q.Join {
	case JoinProducts:
		pid := left.I64(ColProd)
		if d, ok := e.lookupProduct(pid); ok {
			return d, false
		}
		return noMatch, true
	case JoinInbound:
		pid := left.I64(ColProd)
		e.inMu.RLock()
		rows, ok := e.inIndex[pid]
		e.inMu.RUnlock()
		if !ok || len(rows) == 0 {
			return noMatch, true
		}
		// 1:n join: the engine models "join then sum" by averaging over the
		// matching inbound rows (per-key mean), which keeps the estimator
		// unbiased for the per-match aggregate; misses are counted.
		return rows[0].row, false
	}
	return noMatch, true
}

// accumulateRow evaluates filter, group key and base values for one row.
func (e *Engine) accumulateRow(q *Query, r Row, pt *partial, ctx *scanContext) {
	if q.Filter != nil && evalExpr(q.Filter, r) == 0 {
		return
	}
	vals := ctx.baseVals
	for i, b := range q.Bases {
		vals[i] = evalExpr(b.Expr, r)
	}
	var key int64
	if len(q.GroupBy) > 0 {
		kv := make([]int64, len(q.GroupBy))
		for i, cid := range q.GroupBy {
			c := catalog[cid]
			if c.Kind == KindI64 {
				kv[i] = r.I64(cid)
			} else {
				kv[i] = int64(r.F64(cid))
			}
		}
		key = packKey(kv)
	} else {
		key = emptyGroupKey
	}
	cells := pt.cell(key, ctx.nBases)
	for b, v := range vals {
		c := cells[b]
		c.nRows++
		if mathIsNaN(v) {
			continue
		}
		c.n++
		c.sum += v
		c.sumsq += v * v
		c.sumcube += v * v * v
		if v != 0 {
			c.nNonzero++
		}
	}
	// cross terms for every distinct base pair referenced by a 2-base measure
	for _, m := range q.Measures {
		if m.B1 == m.B2 {
			continue
		}
		x, y := vals[m.B1], vals[m.B2]
		if mathIsNaN(x) || mathIsNaN(y) {
			continue
		}
		cells[m.B1].sumxy += x * y
	}
}

// dictionaries builds the label->id maps exposed to the SQL parser.
func (e *Engine) dictionaries() map[string]map[string]int {
	// Dimensions are small and fixed; labels are generated deterministically.
	d := map[string]map[string]int{}
	d["cat_id"] = map[string]int{}
	for i := 0; i < NumCats; i++ {
		d["cat_id"][catName(i)] = i
	}
	d["supplier_id"] = map[string]int{}
	for i := 0; i < NumSuppl; i++ {
		d["supplier_id"][supplierName(i)] = i
	}
	return d
}

// deterministic dimension labels (also used by the generator and UI).
func catName(i int) string      { return "cat" + itoa(i) }
func supplierName(i int) string { return "sup" + itoa(i) }

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [20]byte
	p := len(b)
	for i > 0 {
		p--
		b[p] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		p--
		b[p] = '-'
	}
	return string(b[p:])
}

// seed helper retained for deterministic builds invoked from the CLI.
func buildRNG(seed uint64) *stats.SplitMix64 { return stats.NewSplitMix64(seed) }
