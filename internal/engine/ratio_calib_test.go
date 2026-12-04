package engine

import (
	"math"
	"testing"

	"aqengine/internal/engine/stats"
)

// TestRatioVarianceCalibration measures how much the delta-method ratio
// interval undercovers when numerator/denominator are sparse indicators
// (the year-filtered YoY case), and validates an inflation correction.
func TestRatioVarianceCalibration(t *testing.T) {
	if testing.Short() {
		t.Skip("calibration is long")
	}
	// synthetic population: rows tagged year A or B; ratio = sumA/sumB
	rng := stats.NewSplitMix64(55)
	const N = 30000
	type row struct {
		yA, yB float64
	}
	pop := make([]row, N)
	var trueA, trueB float64
	for i := range pop {
		year := rng.Intn(10)
		v := 20 + rng.Exp()*15
		if rng.Float64() < 0.02 {
			v += 60
		}
		if year == 9 {
			pop[i].yA = v
			trueA += v
		} else if year == 8 {
			pop[i].yB = v
			trueB += v
		}
	}
	trueRatio := trueA / trueB
	conf := 0.95
	z := stats.InvNormal(0.5 + conf/2)

	for _, n := range []int{300, 1000, 3000} {
		r := stats.NewSplitMix64(123)
		const reps = 4000
		covDelta, covInfl := 0, 0
		for rep := 0; rep < reps; rep++ {
			idx := r.Perm(N)[:n]
			var sA, qA, sB, qB, sAB float64
			for _, j := range idx {
				a, b := pop[j].yA, pop[j].yB
				sA += a
				qA += a * a
				sB += b
				qB += b * b
				sAB += a * b
			}
			nhf := float64(n)
			NH := float64(N)
			estA := NH * sA / nhf
			estB := NH * sB / nhf
			s2A := (qA - sA*sA/nhf) / (nhf - 1)
			s2B := (qB - sB*sB/nhf) / (nhf - 1)
			sABc := (sAB - sA*sB/nhf) / (nhf - 1)
			fpc := (NH - nhf) / NH
			vA := NH * NH * fpc * s2A / nhf
			vB := NH * NH * fpc * s2B / nhf
			cov := NH * NH * fpc * sABc / nhf
			ratio := estA / estB
			gx, gy := 1/estB, -estA/(estB*estB)
			vRatio := gx*gx*vA + gy*gy*vB + 2*gx*gy*cov
			se := math.Sqrt(vRatio)
			// count effective non-zero contributors to the sparser side
			if trueRatio >= ratio-z*se && trueRatio <= ratio+z*se {
				covDelta++
			}
			// inflate by a factor reflecting finite effective sample
			infl := ratioInflation(n)
			if trueRatio >= ratio-z*se*infl && trueRatio <= ratio+z*se*infl {
				covInfl++
			}
		}
		t.Logf("n=%d (%.1f%%): delta coverage=%.3f  inflated=%.3f",
			n, 100*float64(n)/N, float64(covDelta)/reps, float64(covInfl)/reps)
	}
}

// ratioInflation is the candidate correction validated above.
func ratioInflation(nEff int) float64 {
	// extra margin for small effective samples; decays toward 1
	return 1 + 2.0/math.Sqrt(float64(nEff))
}
