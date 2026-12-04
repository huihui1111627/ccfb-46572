package engine

import (
	"math"
	"testing"

	"aqengine/internal/engine/stats"
)

// TestSkewCalibration empirically measures the critical-value inflation needed
// to hold 95% coverage under skewed SRS populations. The result informs the
// skewAdjustedCritical function used in production.
func TestSkewCalibration(t *testing.T) {
	if testing.Short() {
		t.Skip("calibration is long")
	}
	// build populations with tunable skewness via gamma-like exponential^p
	makePop := func(rng *stats.SplitMix64, N int, power float64) ([]float64, float64) {
		pop := make([]float64, N)
		var tot, mean float64
		for i := range pop {
			pop[i] = math.Pow(rng.Exp(), power)
			tot += pop[i]
		}
		mean = tot / float64(N)
		var m2, m3 float64
		for _, v := range pop {
			d := v - mean
			m2 += d * d
			m3 += d * d * d
		}
		sd := math.Sqrt(m2 / float64(N))
		skew := (m3 / float64(N)) / (sd * sd * sd)
		return pop, skew
	}
	conf := 0.95
	z := stats.InvNormal(0.5 + conf/2)
	for _, power := range []float64{1.0, 1.5, 2.0} {
		rng := stats.NewSplitMix64(77)
		const N = 20000
		pop, skew := makePop(rng, N, power)
		var trueTotal float64
		for _, v := range pop {
			trueTotal += v
		}
		for _, n := range []int{100, 400} {
			const reps = 3000
			// find inflation factor k by binary search on coverage
			check := func(k float64) float64 {
				cov := 0
				for i := 0; i < reps; i++ {
					idx := stats.PermSeed(N, n, uint64(i)+1)
					var s, q float64
					for _, j := range idx {
						v := pop[j]
						s += v
						q += v * v
					}
					nhf := float64(n)
					est := float64(N) * s / nhf
					s2 := (q - s*s/nhf) / (nhf - 1)
					fpc := float64(N-n) / float64(N)
					v := float64(N) * float64(N) * fpc * s2 / nhf
					hw := k * math.Sqrt(v)
					if trueTotal >= est-hw && trueTotal <= est+hw {
						cov++
					}
				}
				return float64(cov) / reps
			}
			lo, hi := z, z*3
			for hi-lo > 0.01 {
				mid := (lo + hi) / 2
				if check(mid) < 0.95 {
					lo = mid
				} else {
					hi = mid
				}
			}
			t.Logf("power=%.1f skew=%.2f n=%d: critical factor needed=%.3f (z=%.3f, inflation=%.2fx)",
				power, skew, n, hi, z, hi/z)
		}
	}
}
