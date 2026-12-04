package engine

import "math"

// Eval compiles an Expr into a closure over a Row. Booleans are represented as
// 1.0 / 0.0 so they can feed sums directly (indicator variables).
func evalExpr(e *Expr, r Row) float64 {
	switch e.Kind {
	case EKConst:
		return e.Val
	case EKCol:
		c := catalog[e.Col]
		if c.Kind == KindI64 {
			return float64(r.I64(e.Col))
		}
		return r.F64(e.Col)
	case EKNeg:
		return -evalExpr(e.Kids[0], r)
	case EKAdd:
		return evalExpr(e.Kids[0], r) + evalExpr(e.Kids[1], r)
	case EKSub:
		return evalExpr(e.Kids[0], r) - evalExpr(e.Kids[1], r)
	case EKMul:
		return evalExpr(e.Kids[0], r) * evalExpr(e.Kids[1], r)
	case EKDiv:
		d := evalExpr(e.Kids[1], r)
		if d == 0 {
			return math.NaN()
		}
		return evalExpr(e.Kids[0], r) / d
	case EKAnd:
		return b2f(evalExpr(e.Kids[0], r) != 0 && evalExpr(e.Kids[1], r) != 0)
	case EKOr:
		return b2f(evalExpr(e.Kids[0], r) != 0 || evalExpr(e.Kids[1], r) != 0)
	case EKNot:
		return b2f(evalExpr(e.Kids[0], r) == 0)
	case EKEq:
		return b2f(evalExpr(e.Kids[0], r) == evalExpr(e.Kids[1], r))
	case EKNe:
		return b2f(evalExpr(e.Kids[0], r) != evalExpr(e.Kids[1], r))
	case EKLt:
		return b2f(evalExpr(e.Kids[0], r) < evalExpr(e.Kids[1], r))
	case EKLe:
		return b2f(evalExpr(e.Kids[0], r) <= evalExpr(e.Kids[1], r))
	case EKGt:
		return b2f(evalExpr(e.Kids[0], r) > evalExpr(e.Kids[1], r))
	case EKGe:
		return b2f(evalExpr(e.Kids[0], r) >= evalExpr(e.Kids[1], r))
	case EKCase:
		for _, w := range e.Whens {
			if evalExpr(w[0], r) != 0 {
				return evalExpr(w[1], r)
			}
		}
		if e.Else != nil {
			return evalExpr(e.Else, r)
		}
		return 0
	default:
		return math.NaN()
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// JoinedRow overlays two rows. Routing is driven by the query's table set:
// sales columns are global ids < ColPProd, products columns are
// [ColPProd,ColInID), inbound columns are >= ColInID.
type JoinedRow struct {
	left, right Row
	rightStart  int // first global column id served by `right`
}

func (j *JoinedRow) I64(colID int) int64 {
	if colID >= j.rightStart {
		return j.right.I64(colID)
	}
	return j.left.I64(colID)
}
func (j *JoinedRow) F64(colID int) float64 {
	if colID >= j.rightStart {
		return j.right.F64(colID)
	}
	return j.left.F64(colID)
}

// DimensionRow is a Row backed by a plain int64/float64 array (in-memory
// products table, and synthesized "no match" rows).
type DimensionRow struct {
	I map[int]int64
	F map[int]float64
}

func (d *DimensionRow) I64(colID int) int64 {
	if v, ok := d.I[colID]; ok {
		return v
	}
	return 0
}
func (d *DimensionRow) F64(colID int) float64 {
	if v, ok := d.F[colID]; ok {
		return v
	}
	return 0
}
