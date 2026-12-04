package engine

import (
	"math"

	"aqengine/internal/engine/stats"
)

func mathAbs(x float64) float64  { return math.Abs(x) }
func mathSqrt(x float64) float64 { return math.Sqrt(x) }
func mathNaN() float64           { return math.NaN() }
func mathInf() float64           { return math.Inf(1) }
func mathIsNaN(x float64) bool   { return math.IsNaN(x) }

// InvNormalPub re-exports the inverse standard normal CDF for external packages.
func InvNormalPub(p float64) float64 { return stats.InvNormal(p) }
