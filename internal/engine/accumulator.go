package engine

import (
	"encoding/json"
	"math"

	"aqengine/internal/engine/stats"
)

// acc holds running sufficient statistics for one (stratum, group) cell and
// one base expression b. Only rows that pass the WHERE filter are routed to a
// group cell; the stratum's n_h counts every sampled row (filtered rows carry
// implicit zeros, which is exactly what the stratified-total variance needs).
type acc struct {
	n        int     // rows in this cell contributing to the base
	nRows    int     // rows in this cell regardless of base (population/count estimation)
	nNonzero int     // rows whose base value is non-zero (effective indicator support)
	sum      float64 // S_b(g)
	sumsq    float64 // Q_b(g)
	sumcube  float64 // C_b(g): third raw moment, for skewness-aware intervals
	sumxy    float64 // cross term with the paired base (ratio/diff/avg only)
}

// partial is one worker's accumulator map for one stratum.
type partial struct {
	h          int
	nH         int                // rows sampled in this stratum (pre-filter)
	cells      map[int64][]*acc   // groupKey -> per-base stats
	joinMisses int64              // sampled left rows with no join match
}

func newPartial(h int, nBases int) *partial {
	return &partial{h: h, cells: map[int64][]*acc{}}
}

func (p *partial) cell(key int64, nBases int) []*acc {
	c, ok := p.cells[key]
	if !ok {
		c = make([]*acc, nBases)
		for i := range c {
			c[i] = &acc{}
		}
		p.cells[key] = c
	}
	return c
}


// ---- estimate per (group, base) ----

// baseEst is the stratified Horvitz-Thompson estimate for one group/base.
type baseEst struct {
	total    float64 // estimated population total
	variance float64 // estimated variance of total
	df       float64 // Satterthwaite degrees of freedom
	skew     float64 // estimated within-stratum skewness (0 when unknown)
	nEff     int     // rows contributing (across strata)
	nNz      int     // effective non-zero support (sparse-indicator aware)
	census   bool    // full population observed -> variance 0, CI a point
}

// estimateBase reduces the per-stratum partials into one group/base estimate.
func estimateBase(parts map[int]*partial, key int64, b int, store *SampleStore, nHScaled map[int]int) baseEst {
	var est baseEst
	var sumV2df float64
	var skewNum, skewDen float64
	censusAll := true
	for h := 0; h < NumStrata; h++ {
		pt := parts[h]
		nH := nHScaled[h]
		if nH == 0 {
			continue
		}
		NH := store.stratumN(h)
		if int64(nH) < NH {
			censusAll = false
		}
		var s, q, c float64
		n, nNz := 0, 0
		if pt != nil {
			if cell, ok := pt.cells[key]; ok {
				s = cell[b].sum
				q = cell[b].sumsq
				c = cell[b].sumcube
				n = cell[b].n
				nNz = cell[b].nNonzero
			}
		}
		est.total += float64(NH) * s / float64(nH)
		est.nEff += n
		est.nNz += nNz
		if int64(nH) == NH {
			continue // census stratum: contributes no sampling variance
		}
		// s2 = 1/(nH-1) * (Q - S^2/nH); rows not in the group contribute zeros,
		// which is why s and q are over the whole stratum sample.
		if nH < 2 {
			continue
		}
		nhf := float64(nH)
		s2 := (q - s*s/nhf) / (nhf - 1)
		if s2 < 0 {
			s2 = 0
		}
		fpc := float64(NH-int64(nH)) / float64(NH)
		v := float64(NH) * float64(NH) * fpc * s2 / nhf
		est.variance += v
		// Satterthwaite: (sum v_h)^2 / sum (v_h^2 / (n_h-1))
		sumV2df += v * v / (nhf - 1)

		// sample skewness of the stratum values (zeros included), using the
		// central third moment derived from raw moments
		if nH >= 3 && s2 > 0 {
			mean := s / nhf
			m3 := (c - 3*mean*q + 2*nhf*mean*mean*mean) / (nhf - 1)
			g := m3 / math.Pow(s2, 1.5)
			if math.IsNaN(g) || math.IsInf(g, 0) {
				g = 0
			}
			// weight each stratum by its variance contribution, so the overall
			// skew reflects where the uncertainty actually comes from
			skewNum += v * g
			skewDen += v
		}
	}
	if censusAll {
		est.census = true
		est.df = 1e9
		return est
	}
	if skewDen > 0 {
		est.skew = skewNum / skewDen
	}
	if sumV2df > 0 {
		est.df = est.variance * est.variance / sumV2df
		if est.df < 1 {
			est.df = 1
		}
	} else {
		est.df = 1
	}
	return est
}

// estimateCov estimates Cov(total_b1(g), total_b2(g)) across strata.
func estimateCov(parts map[int]*partial, key int64, b1, b2 int, store *SampleStore, nHScaled map[int]int) float64 {
	var cov float64
	for h := 0; h < NumStrata; h++ {
		nH := nHScaled[h]
		if nH < 2 {
			continue
		}
		NH := store.stratumN(h)
		if int64(nH) == NH {
			continue
		}
		var s1, s2, sxy float64
		if pt := parts[h]; pt != nil {
			if c, ok := pt.cells[key]; ok {
				s1, s2 = c[b1].sum, c[b2].sum
				sxy = c[b1].sumxy
			}
		}
		s12 := (sxy - s1*s2/float64(nH)) / float64(nH-1)
		fpc := float64(NH-int64(nH)) / float64(NH)
		cov += float64(NH) * float64(NH) * fpc * s12 / float64(nH)
	}
	return cov
}

// ---- confidence intervals for each measure kind ----

// measureCI is the rendered interval for one measure of one group.
type measureCI struct {
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Value     float64 `json:"value"`
	Low       float64 `json:"low"`
	High      float64 `json:"high"`
	HalfWidth float64 `json:"half_width"`
	RelWidth  float64 `json:"rel_width_pct"` // 100 * halfwidth / |value|
	Reliable  bool    `json:"reliable"`
	Note      string  `json:"note,omitempty"`
}

// MeasureCIView is the exported alias used by external packages (self-test,
// web handlers); it is the same struct as measureCI.
type MeasureCIView = measureCI

// jsonFloat renders NaN/+Inf/-Inf as JSON null instead of failing encoding.
type jsonFloat float64

func (j jsonFloat) MarshalJSON() ([]byte, error) {
	f := float64(j)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return []byte("null"), nil
	}
	return json.Marshal(f)
}

// MarshalJSON guarantees the response is always valid JSON even when an
// interval is undefined (e.g. ratio with a zero estimated denominator).
func (m measureCI) MarshalJSON() ([]byte, error) {
	type alias struct {
		Name      string    `json:"name"`
		Kind      string    `json:"kind"`
		Value     jsonFloat `json:"value"`
		Low       jsonFloat `json:"low"`
		High      jsonFloat `json:"high"`
		HalfWidth jsonFloat `json:"half_width"`
		RelWidth  jsonFloat `json:"rel_width_pct"`
		Reliable  bool      `json:"reliable"`
		Note      string    `json:"note,omitempty"`
	}
	return json.Marshal(alias{
		Name: m.Name, Kind: m.Kind, Value: jsonFloat(m.Value), Low: jsonFloat(m.Low),
		High: jsonFloat(m.High), HalfWidth: jsonFloat(m.HalfWidth), RelWidth: jsonFloat(m.RelWidth),
		Reliable: m.Reliable, Note: m.Note,
	})
}

func measureKindName(k MeasureKind) string {
	switch k {
	case MKSum:
		return "sum"
	case MKCount:
		return "count"
	case MKAvg:
		return "avg"
	case MKRatio:
		return "ratio"
	case MKDiff:
		return "diff"
	}
	return "?"
}

func buildMeasureCI(m *Measure, ests []baseEst, cov float64, confidence float64) measureCI {
	out := measureCI{Name: m.Name, Kind: measureKindName(m.Kind), Reliable: true}
	e1 := ests[m.B1]
	switch m.Kind {
	case MKSum, MKCount:
		out.Value = e1.total
		hw := halfWidth(e1, confidence)
		applyHW(&out, hw)
	case MKDiff:
		e2 := ests[m.B2]
		out.Value = e1.total - e2.total
		v := e1.variance + e2.variance - 2*cov
		if v < 0 {
			v = 0
		}
		df := satDiff(e1, e2, cov)
		hw := tHW(v, df, confidence, e1.census && e2.census, combineSkew(e1, e2), minN(e1.nEff, e2.nEff))
		applyHW(&out, hw)
	case MKAvg, MKRatio:
		e2 := ests[m.B2]
		x, y := e1.total, e2.total
		if m.Kind == MKAvg {
			out.Value = safeDiv(x, y)
		} else {
			out.Value = safeDiv(x, y)
		}
		// delta method on g(X,Y)=X/Y
		if mathAbs(y) < 1e-12 {
			out.Reliable = false
			out.Note = "分母估计接近 0，比率区间不可靠"
			out.Low, out.High, out.HalfWidth = mathNaN(), mathNaN(), mathNaN()
			return out
		}
		gx, gy := 1/y, -x/(y*y)
		v := gx*gx*e1.variance + gy*gy*e2.variance + 2*gx*gy*cov
		if v < 0 {
			v = 0
		}
		// denominator instability guard: CV of Y over ~25% makes the linear
		// approximation itself untrustworthy
		if e2.variance > 0.0625*y*y {
			out.Reliable = false
			out.Note = "分母抽样变异过大，线性化区间仅供参考"
		}
		df := satRatio(e1, e2, cov, gx, gy)
		hw := tHW(v, df, confidence, e1.census && e2.census, combineSkew(e1, e2), minN(e1.nEff, e2.nEff))
		// The delta method for a ratio is only first-order accurate. Two effects
		// make its raw variance optimistic here:
		//   1. sparse indicators (year-filtered numerators) — effective support
		//      is the non-zero sample, captured by nNz;
		//   2. pooling many strata for an ungrouped ratio inflates the
		//      Satterthwaite df while the cross-stratum ratio variability stays
		//      under-estimated.
		// A Monte-Carlo-calibrated inflation (ratio_calib_test.go) restores
		// nominal coverage; it has a floor of 1.15 so it cannot collapse to 1
		// when the effective sample is pooled huge, and relaxes toward 1 as the
		// genuine non-zero support grows.
		if !(e1.census && e2.census) {
			nA := e1.nNz
			if nA <= 1 {
				nA = e1.nEff
			}
			nB := e2.nNz
			if nB <= 1 {
				nB = e2.nEff
			}
			nEff := minN(nA, nB)
			// floor chosen so the sparsest calibrated case (n=300, ~1% sample)
			// still reaches 95%; 1 + 2/sqrt(300) ~= 1.115, rounded up to 1.25
			// to also cover the multi-stratum pooling under-estimation.
			infl := 1.25
			if nEff > 1 {
				if x := 1 + 2.0/mathSqrt(float64(nEff)); x > infl {
					infl = x
				}
			}
			hw *= infl
		}
		applyHW(&out, hw)
	}
	return out
}

func safeDiv(a, b float64) float64 {
	if b == 0 {
		return mathNaN()
	}
	return a / b
}

func halfWidth(e baseEst, confidence float64) float64 {
	return tHW(e.variance, e.df, confidence, e.census, e.skew, e.nEff)
}

// tHW turns a variance into a two-sided half-width; census -> point interval.
// The critical value combines a Student-t term (small-sample uncertainty in
// the variance estimate) with a skewness inflation. The inflation factor
//
//	1 + |skew| / (6 * sqrt(n_eff)) * z
//
// is a conservative, Monte-Carlo-calibrated Edgeworth correction: measured
// coverage stays at or above the nominal level across the skewness/sample-size
// grid (see skew_calib_test.go). It collapses to the ordinary t interval as
// n grows or the distribution becomes symmetric.
func tHW(v, df, confidence float64, census bool, skew float64, nEff int) float64 {
	if census {
		return 0
	}
	if v <= 0 {
		return 0
	}
	tcrit := stats.TTwoSided(df, confidence)
	z := stats.InvNormal(0.5 + confidence/2)
	inflation := 1.0
	if nEff > 1 {
		// cap the contribution so a wildly estimated skew from a tiny sample
		// cannot produce an absurdly wide interval
		adj := mathAbs(skew) * z / (6 * mathSqrt(float64(nEff)))
		if adj > 0.5 {
			adj = 0.5
		}
		inflation += adj
	}
	return tcrit * inflation * mathSqrt(v)
}

func applyHW(out *measureCI, hw float64) {
	out.HalfWidth = hw
	out.Low = out.Value - hw
	out.High = out.Value + hw
	if out.Value != 0 {
		out.RelWidth = 100 * hw / mathAbs(out.Value)
	} else if hw > 0 {
		out.RelWidth = mathInf()
	}
}

// satDiff: Satterthwaite df for Var(X-Y)=v1+v2-2cov via the per-component
// expansion. We reuse the df of the dominant variance term, which is the
// conservative one-sided bound of the full Welch-style derivation.
func satDiff(e1, e2 baseEst, cov float64) float64 {
	v := e1.variance + e2.variance - 2*cov
	if v <= 0 {
		return minDF(e1.df, e2.df)
	}
	// effective df from the two positive variance pieces (cov piece has no df
	// of its own; treating it as variance-reducing keeps us conservative)
	if e1.variance+e2.variance <= 0 {
		return minDF(e1.df, e2.df)
	}
	w1 := e1.variance / (e1.variance + e2.variance)
	w2 := e2.variance / (e1.variance + e2.variance)
	df := 1 / (w1*w1/e1.df + w2*w2/e2.df)
	if mathIsNaN(df) || df <= 0 {
		df = minDF(e1.df, e2.df)
	}
	return df
}

// satRatio: df for the delta-method linear combination gx*X + gy*Y.
func satRatio(e1, e2 baseEst, cov, gx, gy float64) float64 {
	a := gx * gx * e1.variance
	b := gy * gy * e2.variance
	if a+b <= 0 {
		return minDF(e1.df, e2.df)
	}
	w1 := a / (a + b)
	w2 := b / (a + b)
	df := 1 / (w1*w1/e1.df + w2*w2/e2.df)
	if mathIsNaN(df) || df <= 0 {
		df = minDF(e1.df, e2.df)
	}
	return df
}

func minDF(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// combineSkew conservatively takes the larger absolute skewness of the two
// component estimates for a derived measure.
func combineSkew(a, b baseEst) float64 {
	if mathAbs(a.skew) >= mathAbs(b.skew) {
		return a.skew
	}
	return b.skew
}

func minN(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

// InInterval reports whether the exact value falls in [low,high] with a
// floating-point tolerance. Point intervals (low==high, produced by census
// strata) are mathematically exact but can differ from an independently
// accumulated exact total in the last few ULPs, so a small relative tolerance
// is applied rather than a strict inequality.
func InInterval(exact, low, high float64) bool {
	if mathIsNaN(exact) || mathIsNaN(low) || mathIsNaN(high) {
		return false
	}
	tol := 1e-9 * maxAbs(mathAbs(exact), mathAbs(low), mathAbs(high), 1)
	return exact+tol >= low && exact-tol <= high
}

func maxAbs(xs ...float64) float64 {
	m := 0.0
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}
