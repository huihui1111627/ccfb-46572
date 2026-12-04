package engine_test

import (
	"math"
	"path/filepath"
	"testing"

	"aqengine/internal/datagen"
	"aqengine/internal/engine"
)

// TestMonteCarloCoverage rebuilds the stratified sample many times with
// independent realizations and checks the empirical CI coverage against the
// nominal confidence level. It is the statistical backbone of the self-test:
// the intervals must cover at least the claimed level in repeated sampling.
func TestMonteCarloCoverage(t *testing.T) {
	if testing.Short() {
		t.Skip("monte carlo coverage test is long")
	}
	dir := t.TempDir()
	cfg := datagen.Config{Dir: dir, SalesRows: 80000, InboundRows: 4000, Seed: 20251205, ShardRows: 50000}
	if err := datagen.Generate(cfg); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT SUM(amount) FROM sales",
		"SELECT town_id, SUM(amount) AS a FROM sales GROUP BY town_id",
		"SELECT RATIO(SUM(CASE WHEN year=2025 THEN amount ELSE 0 END), SUM(CASE WHEN year=2024 THEN amount ELSE 0 END)) FROM sales",
		"SELECT cat_id, AVG(qty) AS a FROM sales GROUP BY cat_id",
	}
	const reps = 120
	const nominal = 0.90
	cover := make([]int, len(queries))
	total := make([]int, len(queries))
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
				for _, mv := range mvs {
					var ci *engine.MeasureCIView
					for i := range g.Measures {
						if g.Measures[i].Name == mv.Name {
							ci = &g.Measures[i]
						}
					}
					if ci == nil {
						continue
					}
					total[qi]++
					if engine.InInterval(mv.Value, ci.Low, ci.High) {
						cover[qi]++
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
			t.Errorf("coverage %.3f < nominal %.3f - tol %.3f for %s", rate, nominal, tol, sql)
		} else {
			t.Logf("coverage %.3f over %d intervals for %s", rate, total[qi], sql)
		}
	}
}
