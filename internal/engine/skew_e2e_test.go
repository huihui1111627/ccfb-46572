package engine_test

import (
	"math"
	"path/filepath"
	"testing"

	"aqengine/internal/datagen"
	"aqengine/internal/engine"
)

// TestSkewCorrectedCoverageE2E rebuilds samples over a skewed dataset and
// confirms the production engine (skew-aware intervals) holds nominal coverage
// for the hardest grouped and ratio queries.
func TestSkewCorrectedCoverageE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e coverage is long")
	}
	dir := t.TempDir()
	cfg := datagen.Config{Dir: dir, SalesRows: 120000, InboundRows: 8000, Seed: 20251205, ShardRows: 60000}
	if err := datagen.Generate(cfg); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT SUM(amount) FROM sales",
		"SELECT town_id, SUM(amount) AS a FROM sales GROUP BY town_id",
		"SELECT town_id, RATIO(SUM(CASE WHEN year=2025 THEN amount ELSE 0 END), SUM(CASE WHEN year=2024 THEN amount ELSE 0 END)) AS yoy FROM sales GROUP BY town_id",
		"SELECT cat_id, AVG(qty) AS a FROM sales GROUP BY cat_id",
	}
	const reps = 80
	const nominal = 0.95
	cover := make([]int, len(queries))
	total := make([]int, len(queries))
	smallCover, smallTotal := 0, 0
	for rep := 0; rep < reps; rep++ {
		ss, err := engine.CreateOrOpenSampleStore(filepath.Join(dir, "samples", "sales"),
			engine.TblSales, engine.SalesRecSize, engine.SalesSampleFields)
		if err != nil {
			t.Fatal(err)
		}
		tbl, err := engine.OpenTable(filepath.Join(dir, "sales"))
		if err != nil {
			t.Fatal(err)
		}
		if err := ss.BuildFromTable(tbl, engine.ColYear, engine.ColTown, uint64(7000+rep), nil); err != nil {
			t.Fatal(err)
		}
		ss.Close()
		tbl.Close()

		e, err := engine.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		for qi, sql := range queries {
			ex, err := e.RunExact(sql)
			if err != nil {
				t.Fatal(err)
			}
			ap, err := e.RunApprox(engine.ApproxRequest{SQL: sql, Confidence: nominal, MaxRounds: 12, MaxRelErr: 2}, nil)
			if err != nil {
				t.Fatal(err)
			}
			final := ap.Rounds[len(ap.Rounds)-1]
			apGroups := map[string]*engine.GroupResult{}
			for _, g := range final.Groups {
				apGroups[engine.GroupLabel(g.KeyVals)] = g
			}
			for label, mvs := range ex.Groups {
				g := apGroups[label]
				if g == nil {
					total[qi]++
					continue
				}
				isSmall := g.Small
				for _, mv := range mvs {
					var ci *engine.MeasureCIView
					for i := range g.Measures {
						if g.Measures[i].Name == mv.Name {
							ci = &g.Measures[i]
						}
					}
					if ci == nil || math.IsNaN(ci.Low) {
						continue
					}
					total[qi]++
					in := engine.InInterval(mv.Value, ci.Low, ci.High)
					if in {
						cover[qi]++
					}
					if isSmall {
						smallTotal++
						if in {
							smallCover++
						}
					}
				}
			}
		}
		e.Close()
	}
	for qi, sql := range queries {
		rate := float64(cover[qi]) / float64(total[qi])
		tol := 3 * math.Sqrt(nominal*(1-nominal)/float64(total[qi]))
		if rate < nominal-tol {
			t.Errorf("coverage %.3f < %.3f for %s (n=%d)", rate, nominal-tol, sql, total[qi])
		} else {
			t.Logf("coverage %.3f over %d intervals for %s", rate, total[qi], sql)
		}
	}
	if smallTotal > 0 {
		sr := float64(smallCover) / float64(smallTotal)
		t.Logf("small-group coverage %.3f over %d intervals", sr, smallTotal)
		if sr < nominal-3*math.Sqrt(nominal*(1-nominal)/float64(smallTotal)) {
			t.Errorf("small-group undercoverage %.3f", sr)
		}
	}
}
