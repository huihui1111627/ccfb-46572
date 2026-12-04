package engine

import (
	"sort"
	"sync"
	"time"
)

// ensureInboundIndex builds the prod_id -> rows lookup for fact-fact joins.
// Built once on first use; inbound rows are stored as compact DimensionRows.
func (e *Engine) ensureInboundIndex() error {
	e.inMu.Lock()
	defer e.inMu.Unlock()
	if e.inLoaded {
		return nil
	}
	idx := map[int64][]*indexedInbound{}
	row := &ShardRow{}
	for _, sh := range e.inboundTbl.Shards {
		for i := 0; i < int(sh.rows); i++ {
			row.Bind(sh, i)
			pid := row.I64(ColInProd)
			d := &DimensionRow{I: map[int]int64{}, F: map[int]float64{}}
			for _, f := range e.inboundTbl.Meta.Fields {
				if f.Kind == KindI64 {
					d.I[f.ColID] = row.I64(f.ColID)
				} else {
					d.F[f.ColID] = row.F64(f.ColID)
				}
			}
			idx[pid] = append(idx[pid], &indexedInbound{row: d})
		}
	}
	e.inIndex = idx
	e.inLoaded = true
	return nil
}

// exactAcc is the exact-query per-cell accumulator: plain sums per base.
type exactAcc struct {
	nRows  int
	sums   []float64
	pairXY map[[2]int]float64 // cross terms for base pairs used by ratio/diff/avg
}

// RunExact scans the whole fact table in parallel and returns the ground-truth
// aggregates. Used for the UI comparison view and the self-test harness.
func (e *Engine) RunExact(sql string) (*ExactResult, error) {
	q, err := ParseSQL(sql, e.dictionaries())
	if err != nil {
		if _, ok := err.(*ErrUnsupported); ok {
			return &ExactResult{Error: err.Error()}, nil
		}
		return nil, err
	}
	if q.Join == JoinInbound {
		if err := e.ensureInboundIndex(); err != nil {
			return nil, err
		}
	}
	nBases := len(q.Bases)
	start := time.Now()

	var mu sync.Mutex
	groups := map[int64]*exactAcc{}
	keyVals := map[int64][]int64{}
	var rowsRead, joinMisses int64

	work := make(chan *Shard)
	var wg sync.WaitGroup
	for w := 0; w < 12; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := map[int64]*exactAcc{}
			localKeys := map[int64][]int64{}
			var localMisses int64
			shrow := &ShardRow{}
			joined := &JoinedRow{rightStart: rightStartCol(q)}
			baseVals := make([]float64, nBases)
			for sh := range work {
				for i := 0; i < int(sh.rows); i++ {
					shrow.Bind(sh, i)
					r := Row(shrow)
					if q.Join != JoinNone {
						right, miss := e.joinRight(q, shrow)
						if miss {
							localMisses++
						}
						joined.left, joined.right = shrow, right
						r = joined
					}
					if q.Filter != nil && evalExpr(q.Filter, r) == 0 {
						continue
					}
					for bi, b := range q.Bases {
						baseVals[bi] = evalExpr(b.Expr, r)
					}
					var key int64
					if len(q.GroupBy) > 0 {
						kv := make([]int64, len(q.GroupBy))
						for gi, cid := range q.GroupBy {
							c := catalog[cid]
							if c.Kind == KindI64 {
								kv[gi] = r.I64(cid)
							} else {
								kv[gi] = int64(r.F64(cid))
							}
						}
						key = packKey(kv)
						localKeys[key] = kv
					} else {
						key = emptyGroupKey
					}
					ac := local[key]
					if ac == nil {
						ac = &exactAcc{sums: make([]float64, nBases), pairXY: map[[2]int]float64{}}
						local[key] = ac
					}
					ac.nRows++
					for bi, v := range baseVals {
						if !mathIsNaN(v) {
							ac.sums[bi] += v
						}
					}
					for _, m := range q.Measures {
						if m.B1 != m.B2 {
							x, y := baseVals[m.B1], baseVals[m.B2]
							if !mathIsNaN(x) && !mathIsNaN(y) {
								ac.pairXY[[2]int{m.B1, m.B2}] += x * y
							}
						}
					}
				}
			}
			mu.Lock()
			joinMisses += localMisses
			for k, ac := range local {
				g := groups[k]
				if g == nil {
					g = &exactAcc{sums: make([]float64, nBases), pairXY: map[[2]int]float64{}}
					groups[k] = g
					keyVals[k] = localKeys[k]
				}
				g.nRows += ac.nRows
				for bi := range g.sums {
					g.sums[bi] += ac.sums[bi]
				}
				for pair, v := range ac.pairXY {
					g.pairXY[pair] += v
				}
			}
			mu.Unlock()
		}()
	}
	tbl := e.salesTbl
	if q.Table == TblInbound {
		tbl = e.inboundTbl
	}
	for _, sh := range tbl.Shards {
		rowsRead += sh.rows
		work <- sh
	}
	close(work)
	wg.Wait()

	out := &ExactResult{OK: true, ElapsedMS: time.Since(start).Milliseconds(), RowsRead: rowsRead,
		Groups: map[string][]measureVal{}, GroupRows: map[string]int64{}, JoinMisses: joinMisses}
	keys := make([]int64, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, k := range keys {
		ac := groups[k]
		var mvs []measureVal
		for _, m := range q.Measures {
			mv := measureVal{Name: m.Name, Kind: measureKindName(m.Kind)}
			switch m.Kind {
			case MKSum, MKCount:
				mv.Value = ac.sums[m.B1]
			case MKDiff:
				mv.Value = ac.sums[m.B1] - ac.sums[m.B2]
			case MKAvg:
				if ac.sums[m.B2] != 0 {
					mv.Value = ac.sums[m.B1] / ac.sums[m.B2]
				}
			case MKRatio:
				if ac.sums[m.B2] != 0 {
					mv.Value = ac.sums[m.B1] / ac.sums[m.B2]
				}
			}
			mvs = append(mvs, mv)
		}
		out.Groups[groupLabel(keyVals[k], k)] = mvs
		out.GroupRows[groupLabel(keyVals[k], k)] = int64(ac.nRows)
	}
	return out, nil
}

// GroupLabel exposes the canonical label for a group's key values (shared with
// exact results so external harnesses can match the two).
func GroupLabel(vals []int64) string {
	return groupLabel(vals, packKey(vals))
}

// groupLabel is the string key shared by exact and approximate renderings.
func groupLabel(vals []int64, packed int64) string {
	if packed == emptyGroupKey {
		return "_all"
	}
	s := ""
	for i, v := range vals {
		if i > 0 {
			s += "|"
		}
		s += itoa(int(v))
	}
	return s
}
