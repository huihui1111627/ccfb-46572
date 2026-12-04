package selftest

import (
	"fmt"
	"math"
	"sort"

	"aqengine/internal/engine"
)

// KindRow is one exported per-kind coverage row.
type KindRow struct {
	Kind        string
	Intervals   int
	Covered     int
	SmallInt    int
	SmallCov    int
	Missed      int
	Excluded    int
}

// KindBreakdown returns per-kind statistics sorted by kind name.
func (r *Report) KindBreakdown() []KindRow {
	keys := make([]string, 0, len(r.ByKind))
	for k := range r.ByKind {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]KindRow, 0, len(keys))
	for _, k := range keys {
		s := r.ByKind[k]
		out = append(out, KindRow{Kind: k, Intervals: s.intervals, Covered: s.covered,
			SmallInt: s.smallInt, SmallCov: s.smallCov, Missed: s.missed, Excluded: s.excluded})
	}
	return out
}

// kindStat accumulates coverage for one query kind.
type kindStat struct {
	intervals int
	covered   int
	smallInt  int
	smallCov  int
	missed    int // exact groups the approximate run did not produce
	excluded  int // exact NaN / undefined, not testable
}

// GroupCoverage is one measured interval outcome.
type GroupCoverage struct {
	Query     string
	Kind      string
	Group     string
	Measure   string
	Small     bool
	Exact     float64
	Est       float64
	Low       float64
	High      float64
	Covered   bool
	ReadRows  int
	ReadFrac  float64
	ElapsedMS int64
	Note      string
}

// Report is the full self-test result.
type Report struct {
	Confidence      float64
	Queries         int
	UnsupportedOK   int // MIN/MAX correctly refused
	FailedParse     []string
	Intervals       int
	Covered         int
	WilsonLow       float64
	SmallIntervals  int
	SmallCovered    int
	SmallWilsonLow  float64
	MissedGroups    int
	Excluded        int
	ByKind          map[string]*kindStat
	Details         []GroupCoverage
	ReadFracMean    float64
	ReadFracMax     float64
	ReadFracP50     float64
	ElapsedMSMean   float64
	Pass            bool
	PassReason      string
}

// Options controls a self-test run.
type Options struct {
	NumQueries int
	Seed       uint64
	Confidence float64
	MaxRelErr  float64 // percent; 0 means use time-ish default (fixed rounds)
	DeadlineMS int64
}

// Run executes the whole validation against an open engine.
func Run(e *engine.Engine, opts Options) (*Report, error) {
	if opts.NumQueries <= 0 {
		opts.NumQueries = 300
	}
	if opts.Confidence <= 0 {
		opts.Confidence = 0.95
	}
	gen := NewQueryGen(opts.Seed)
	queries := gen.Generate(opts.NumQueries)

	rep := &Report{Confidence: opts.Confidence, ByKind: map[string]*kindStat{}}
	var readFracs []float64
	var elapsedSum float64
	var elapsedN int

	for qi, q := range queries {
		_ = qi
		// MIN/MAX and friends: must be refused explicitly
		if q.Kind == "unsupported_min" || q.Kind == "unsupported_max" {
			ar, err := e.RunApprox(engine.ApproxRequest{SQL: q.SQL, Confidence: opts.Confidence}, nil)
			if err != nil {
				return nil, err
			}
			if ar.Unsupported {
				rep.UnsupportedOK++
			} else {
				rep.FailedParse = append(rep.FailedParse, q.SQL+" (expected unsupported refusal)")
			}
			continue
		}

		exact, err := e.RunExact(q.SQL)
		if err != nil {
			return nil, err
		}
		if !exact.OK {
			rep.FailedParse = append(rep.FailedParse, q.SQL+" -> "+exact.Error)
			continue
		}
		rep.Queries++
		ks := rep.ByKind[q.Kind]
		if ks == nil {
			ks = &kindStat{}
			rep.ByKind[q.Kind] = ks
		}

		req := engine.ApproxRequest{SQL: q.SQL, Confidence: opts.Confidence,
			MaxRelErr: opts.MaxRelErr, DeadlineMS: opts.DeadlineMS}
		ap, err := e.RunApprox(req, nil)
		if err != nil {
			return nil, err
		}
		if !ap.OK {
			rep.FailedParse = append(rep.FailedParse, q.SQL+" -> "+ap.Error)
			continue
		}
		final := ap.Rounds[len(ap.Rounds)-1]
		elapsedSum += float64(final.ElapsedMS)
		elapsedN++

		// index approximate groups by their label
		apGroups := map[string]*engine.GroupResult{}
		for _, g := range final.Groups {
			apGroups[engine.GroupLabel(g.KeyVals)] = g
		}

		// iterate exact groups so missing approximate groups count as failures
		exactLabels := make([]string, 0, len(exact.Groups))
		for l := range exact.Groups {
			exactLabels = append(exactLabels, l)
		}
		sort.Strings(exactLabels)
		avgRows := avgGroupRows(exact)
		for _, label := range exactLabels {
			exactMeasures := exact.Groups[label]
			apg := apGroups[label]
			if apg == nil {
				ks.missed++
				rep.MissedGroups++
				for _, mv := range exactMeasures {
					if math.IsNaN(mv.Value) {
						ks.excluded++
						rep.Excluded++
						continue
					}
					rep.Intervals++
					ks.intervals++
					rep.Details = append(rep.Details, GroupCoverage{
						Query: q.SQL, Kind: q.Kind, Group: label, Measure: mv.Name,
						Small: isSmall(label, exact.GroupRows[label], avgRows, q.SmallDim),
						Exact: mv.Value, Covered: false, Note: "approx engine produced no interval for this exact group",
					})
				}
				continue
			}
			small := isSmall(label, exact.GroupRows[label], avgRows, q.SmallDim)
			readFrac := 100 * float64(apg.RowsRead) / float64(max1(exact.GroupRows[label]))
			readFracs = append(readFracs, readFrac)
			for _, mv := range exactMeasures {
				if math.IsNaN(mv.Value) {
					ks.excluded++
					rep.Excluded++
					continue
				}
				var ci *engine.MeasureCIView
				for i := range apg.Measures {
					if apg.Measures[i].Name == mv.Name {
						ci = &apg.Measures[i]
						break
					}
				}
				if ci == nil {
					continue
				}
				covered := false
				note := ""
				if math.IsNaN(ci.Low) || math.IsNaN(ci.High) {
					note = "interval undefined (unreliable)"
				} else {
					covered = engine.InInterval(mv.Value, ci.Low, ci.High)
				}
				rep.Intervals++
				ks.intervals++
				if covered {
					rep.Covered++
					ks.covered++
				}
				if small {
					rep.SmallIntervals++
					ks.smallInt++
					if covered {
						rep.SmallCovered++
						ks.smallCov++
					}
				}
				rep.Details = append(rep.Details, GroupCoverage{
					Query: q.SQL, Kind: q.Kind, Group: label, Measure: mv.Name, Small: small,
					Exact: mv.Value, Est: ci.Value, Low: ci.Low, High: ci.High, Covered: covered,
					ReadRows: apg.RowsRead, ReadFrac: readFrac, ElapsedMS: final.ElapsedMS, Note: note,
				})
			}
		}
	}

	if elapsedN > 0 {
		rep.ElapsedMSMean = elapsedSum / float64(elapsedN)
	}
	if len(readFracs) > 0 {
		sort.Float64s(readFracs)
		rep.ReadFracP50 = readFracs[len(readFracs)/2]
		var sum, mx float64
		for _, f := range readFracs {
			sum += f
			if f > mx {
				mx = f
			}
		}
		rep.ReadFracMean = sum / float64(len(readFracs))
		rep.ReadFracMax = mx
	}
	rep.WilsonLow = wilsonLower(rep.Covered, rep.Intervals, opts.Confidence)
	rep.SmallWilsonLow = wilsonLower(rep.SmallCovered, rep.SmallIntervals, opts.Confidence)

	// pass rule: empirical coverage at least the nominal level, and its Wilson
	// lower bound no more than 2 percentage points under nominal
	rep.Pass, rep.PassReason = decidePass(rep, opts.Confidence)
	return rep, nil
}

func decidePass(rep *Report, nominal float64) (bool, string) {
	if rep.Intervals == 0 {
		return false, "no intervals were produced"
	}
	emp := float64(rep.Covered) / float64(rep.Intervals)
	if emp < nominal {
		return false, fmt.Sprintf("总体覆盖率 %.2f%% 低于声称的 %.0f%%", 100*emp, 100*nominal)
	}
	if rep.WilsonLow < nominal-0.02 {
		return false, fmt.Sprintf("总体覆盖率 Wilson 下界 %.2f%% 过低（样本不足或区间偏窄）", 100*rep.WilsonLow)
	}
	if rep.SmallIntervals > 0 {
		sEmp := float64(rep.SmallCovered) / float64(rep.SmallIntervals)
		if sEmp < nominal {
			return false, fmt.Sprintf("小分组覆盖率 %.2f%% 低于声称的 %.0f%%", 100*sEmp, 100*nominal)
		}
		if rep.SmallWilsonLow < nominal-0.03 {
			return false, fmt.Sprintf("小分组 Wilson 下界 %.2f%% 过低", 100*rep.SmallWilsonLow)
		}
	}
	if len(rep.FailedParse) > 0 {
		return false, fmt.Sprintf("%d 条查询解析/执行失败", len(rep.FailedParse))
	}
	return true, "覆盖率不低于声称置信水平，小分组单独达标"
}

// wilsonLower returns the Wilson score lower bound of a binomial proportion.
func wilsonLower(success, n int, confidence float64) float64 {
	if n == 0 {
		return 0
	}
	// normal quantile for two-sided confidence (0.95 -> 1.9599...)
	z := invNormal(0.5+confidence/2)
	p := float64(success) / float64(n)
	z2 := z * z
	denom := 1 + z2/float64(n)
	center := p + z2/(2*float64(n))
	margin := z * math.Sqrt(p*(1-p)/float64(n)+z2/(4*float64(n)*float64(n)))
	return (center - margin) / denom
}

func invNormal(p float64) float64 { return engine.InvNormalPub(p) }

func avgGroupRows(ex *engine.ExactResult) float64 {
	if len(ex.GroupRows) == 0 {
		return 0
	}
	var s int64
	for _, n := range ex.GroupRows {
		s += n
	}
	return float64(s) / float64(len(ex.GroupRows))
}

func isSmall(label string, rows int64, avg float64, smallDim bool) bool {
	if rows > 0 && avg > 0 && float64(rows) < engine.SmallGroupShare*avg {
		return true
	}
	return smallDim
}

func max1(n int64) int64 {
	if n < 1 {
		return 1
	}
	return n
}
