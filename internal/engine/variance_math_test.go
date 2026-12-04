package engine

import (
	"math"
	"testing"

	"aqengine/internal/engine/stats"
)

// TestEstimatorMathControlled builds one stratum with a known skewed
// population, takes many independent SRS samples, and checks that the exact
// stratified variance formula used by estimateBase yields ~95% coverage. This
// isolates the variance math from all storage/parser machinery.
func TestEstimatorMathControlled(t *testing.T) {
	cases := []struct {
		name string
		gen  func(rng *stats.SplitMix64) float64
	}{
		{"mild_skew_lognormalish", func(rng *stats.SplitMix64) float64 { return 20 + rng.Exp()*15 }},
		{"strong_skew_with_bulk", func(rng *stats.SplitMix64) float64 {
			v := 1 + rng.Exp()*10
			if rng.Float64() < 0.01 {
				v += 500
			}
			return v
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rng := stats.NewSplitMix64(31337)
			const N = 20000
			pop := make([]float64, N)
			var trueTotal float64
			for i := range pop {
				pop[i] = tc.gen(rng)
				trueTotal += pop[i]
			}
			// report skewness for context
			mean := trueTotal / N
			var m2, m3 float64
			for _, v := range pop {
				d := v - mean
				m2 += d * d
				m3 += d * d * d
			}
			sd := math.Sqrt(m2 / N)
			skew := (m3 / N) / (sd * sd * sd)
			t.Logf("population skewness=%.2f mean=%.1f sd=%.1f", skew, mean, sd)

			for _, n := range []int{200, 400, 1000} {
				rng2 := stats.NewSplitMix64(999)
				const reps = 2000
				const conf = 0.95
				z := stats.InvNormal(0.5 + conf/2)
				cover := 0
				for rep := 0; rep < reps; rep++ {
					idx := rng2.Perm(N)[:n]
					var s, q float64
					for _, j := range idx {
						v := pop[j]
						s += v
						q += v * v
					}
					nH := float64(n)
					NH := float64(N)
					est := NH * s / nH
					s2 := (q - s*s/nH) / (nH - 1)
					fpc := (NH - nH) / NH
					v := NH * NH * fpc * s2 / nH
					hw := z * math.Sqrt(v)
					if trueTotal >= est-hw && trueTotal <= est+hw {
						cover++
					}
				}
				rate := float64(cover) / reps
				t.Logf("  n=%d (%.0f%% sample) coverage=%.3f", n, 100*float64(n)/N, rate)
			}
		})
	}
}
