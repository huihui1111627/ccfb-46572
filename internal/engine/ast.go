package engine

import "fmt"

// ---- Expression AST (scalar expressions evaluated per row) ----

type ExprKind int

const (
	EKCol ExprKind = iota
	EKConst
	EKAdd
	EKSub
	EKMul
	EKDiv
	EKNeg
	EKAnd
	EKOr
	EKNot
		EKEq
	EKNe
	EKLt
	EKLe
	EKGt
	EKGe
	EKCase
)

// Expr is a typed scalar expression. No NULLs exist in the generated data;
// CASE without ELSE yields 0 (which is the neutral value for SUM).
type Expr struct {
	Kind ExprKind
	Col  int     // EKCol: global column id
	Val  float64 // EKConst
	Kids []*Expr
	// EKCase: Whens[i] is (cond, then); Else is optional (nil -> 0)
	Whens [][2]*Expr
	Else  *Expr
}

// ---- Measures ----

type MeasureKind int

const (
	MKSum MeasureKind = iota
	MKCount
	MKAvg
	MKRatio
	MKDiff
)

// Measure is one output column. RATIO/DIFF/AVG are kept as first-class
// constructs so the engine can propagate covariance instead of adding the two
// sides' error bars (requirement 3).
type Measure struct {
	Kind MeasureKind
	Name string
	// B1/B2 are base-aggregator indices into Query.Bases.
	// Sum/Count use B1; Ratio/Diff/Avg use B1 and B2 (Avg: B2 = COUNT(*)).
	B1, B2 int
}

// Base is one raw per-row expression whose population total we estimate:
// SUM(expr) or COUNT(*) (expr == constant 1).
type Base struct {
	Expr *Expr
}

// ---- Join ----

type JoinKind int

const (
	JoinNone JoinKind = iota
	JoinProducts            // fact -> products dimension (1:1 lookup)
	JoinInbound             // sales -> inbound fact (1:n index lookup)
)

// Query is the parsed, validated logical query.
type Query struct {
	Table    string    // TblSales or TblInbound
	Join     JoinKind
	Filter   *Expr     // nil == no filter
	GroupBy  []int     // global column ids
	Measures []*Measure
	Bases    []*Base
	Confidence float64 // 0..1, e.g. 0.95
}

// ErrUnsupported marks query shapes approximate sampling cannot answer
// honestly (MIN/MAX, DISTINCT counts, ...). Requirement 5: say so explicitly.
type ErrUnsupported struct{ Msg string }

func (e *ErrUnsupported) Error() string { return e.Msg }

func unsupported(format string, args ...any) error {
	return &ErrUnsupported{Msg: fmt.Sprintf(format, args...)}
}
