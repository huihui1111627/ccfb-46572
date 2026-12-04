// Package stats provides distribution functions used to build confidence intervals.
//
// Everything here follows well-established numerical recipes:
//   - regularized incomplete beta and its inverse (Numerical Recipes)
//   - inverse normal via Acklam's rational approximation
//   - Student-t quantile via inverse beta / bisection
package stats

import (
	"math"
)

// ---- regularized incomplete beta I_x(a,b) ----

func betacf(x, a, b float64) float64 {
	const maxIter = 200
	const eps = 3e-14
	const fpMin = 1e-300
	qab, qap, qam := a+b, a+1.0, a-1.0
	c := 1.0
	d := 1.0 - qab*x/qap
	if math.Abs(d) < fpMin {
		d = fpMin
	}
	d = 1.0 / d
	h := d
	for m := 1; m <= maxIter; m++ {
		m2 := 2 * m
		// Numerical Recipes betacf, kept exact.
		aa := float64(m) * (b - float64(m)) * x / ((qam + float64(m2)) * (a + float64(m2)))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		h *= d * c
		aa = -(a + float64(m)) * (qab + float64(m)) * x / ((a + float64(m2)) * (qap + float64(m2)))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		del := d * c
		h *= del
		if math.Abs(del-1.0) < eps {
			break
		}
	}
	return h
}

// Betai returns the regularized incomplete beta function I_x(a,b).
func Betai(x, a, b float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	// factor in front of the continued fraction, in log space to avoid overflow
	lgAB, _ := math.Lgamma(a + b)
	lgA, _ := math.Lgamma(a)
	lgB, _ := math.Lgamma(b)
	bt := math.Exp(lgAB-lgA-lgB + a*math.Log(x) + b*math.Log(1-x))
	if x < (a+1)/(a+b+2) {
		return bt * betacf(x, a, b) / a
	}
	return 1 - bt*betacf(1-x, b, a)/b
}

// InverseBetai solves I_x(a,b) = p for x (0 < p < 1).
func InverseBetai(a, b, p float64) float64 {
	if p <= 0 {
		return 0
	}
	if p >= 1 {
		return 1
	}
	// bisection, 60 iterations -> far beyond float64 resolution needed here
	lo, hi := 0.0, 1.0
	for i := 0; i < 70; i++ {
		mid := (lo + hi) / 2
		if mid == lo || mid == hi {
			return mid
		}
		if Betai(mid, a, b) < p {
			lo = mid
		} else {
			hi = mid
		}
	}
	return (lo + hi) / 2
}

// ---- inverse standard normal (Acklam 2003) ----

func InvNormal(p float64) float64 {
	const a1 = -3.969683028665376e+01
	const a2 = 2.209460984245205e+02
	const a3 = -2.759285104469687e+02
	const a4 = 1.383577518672690e+02
	const a5 = -3.066479806614716e+01
	const a6 = 2.506628277459239e+00
	const b1 = -5.447609879822406e+01
	const b2 = 1.615858368580409e+02
	const b3 = -1.556989798598866e+02
	const b4 = 6.680131188771972e+01
	const b5 = -1.328068155288572e+01
	const c1 = -7.784894002430293e-03
	const c2 = -3.223964580411365e-01
	const c3 = -2.400758277161838e+00
	const c4 = -2.549732539343734e+00
	const c5 = 4.374664141464968e+00
	const c6 = 2.938163982698783e+00
	const d1 = 7.784695709041462e-03
	const d2 = 3.224671290700398e-01
	const d3 = 2.445134137142996e+00
	const d4 = 3.754408661907416e+00
	const plow, phigh = 0.02425, 1-0.02425

	switch {
	case p <= 0:
		return math.Inf(-1)
	case p >= 1:
		return math.Inf(1)
	case p < plow:
		q := math.Sqrt(-2 * math.Log(p))
		return (((((c1*q+c2)*q+c3)*q+c4)*q+c5)*q + c6) / ((((d1*q+d2)*q+d3)*q+d4)*q + 1)
	case p <= phigh:
		q := p - 0.5
		r := q * q
		return (((((a1*r+a2)*r+a3)*r+a4)*r+a5)*r + a6) * q / (((((b1*r+b2)*r+b3)*r+b4)*r+b5)*r + 1)
	default:
		q := math.Sqrt(-2 * math.Log(1-p))
		return -(((((c1*q+c2)*q+c3)*q+c4)*q+c5)*q + c6) / ((((d1*q+d2)*q+d3)*q+d4)*q + 1)
	}
}

// InvNormalPub is the exported inverse standard normal for external callers.
func InvNormalPub(p float64) float64 { return InvNormal(p) }

// Uses symmetry and I_x(df/2, 1/2) = 2 * P(T <= -sqrt(df*x/(1-x))) (for x in (0,1)).
func TQuantile(df, p float64) float64 {
	if df <= 0 || math.IsNaN(df) {
		return InvNormal(p)
	}
	// very large df: normal is plenty
	if df > 1e6 {
		return InvNormal(p)
	}
	// For t>0 with upper-tail probability alpha:
	// I_{df/(df+t^2)}(df/2,1/2) = 2*alpha
	// => x = InverseBetai(df/2, 1/2, 2*alpha), t = sqrt(df*(1-x)/x).
	// The one-sided tail mass is min(p, 1-p); sign comes from p vs 0.5.
	alpha := p
	if alpha > 0.5 {
		alpha = 1 - alpha
	}
	if alpha == 0 {
		return 0
	}
	x := InverseBetai(df/2, 0.5, 2*alpha)
	t := math.Sqrt(df * (1 - x) / x)
	if p > 0.5 {
		return t
	}
	return -t
}

var tCache = map[uint64]float64{}

// TTwoSided returns the critical value for a two-sided interval with the given
// confidence level (e.g. 0.95 -> 1.96-ish) and degrees of freedom.
func TTwoSided(df, confidence float64) float64 {
	key := math.Float64bits(df) ^ math.Float64bits(confidence)
	if v, ok := tCache[key]; ok {
		return v
	}
	v := TQuantile(df, 0.5+confidence/2)
	tCache[key] = v
	return v
}
// InvBetaPub is the exported inverse regularized beta for debugging.
func InvBetaPub(a, b, p float64) float64 { return InverseBetai(a, b, p) }
