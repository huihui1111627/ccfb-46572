package engine

import "math"

// Column kinds. All business keys/dimensions are int64 (dictionary ids),
// measures are float64.
type ColKind uint8

const (
	KindI64 ColKind = iota
	KindF64
)

// Column is one column of one table. ID is the engine-global column id used
// in queries and the Row interface.
type Column struct {
	ID   int
	Table string
	Name string
	Kind ColKind
}

// Fixed column catalog. Keeping the catalog fixed (rather than DDL-driven)
// keeps the whole engine tiny while still covering every query shape asked
// for: filters, group-bys, sums/counts/avgs, ratios, diffs, and joins.
const (
	// sales (fact table, billions of rows in the real system)
	ColID = iota
	ColYear
	ColTown
	ColCat
	ColProd
	ColSupplier
	ColMonth
	ColDay
	ColQty
	ColAmount
	ColCost
	// products (dimension)
	ColPProd
	ColPCat
	ColPSupplier
	ColBasePrice
	ColPackSize
	// inbound (second fact, for fact-fact joins)
	ColInID
	ColInYear
	ColInTown
	ColInProd
	ColInSupplier
	ColInMonth
	ColInQty
	ColInCost
	NumCols
)

var catalog = func() [NumCols]*Column {
	var c [NumCols]*Column
	mk := func(id int, table, name string, kind ColKind) *Column {
		return &Column{ID: id, Table: table, Name: name, Kind: kind}
	}
	c[ColID] = mk(ColID, "sales", "id", KindI64)
	c[ColYear] = mk(ColYear, "sales", "year", KindI64)
	c[ColTown] = mk(ColTown, "sales", "town_id", KindI64)
	c[ColCat] = mk(ColCat, "sales", "cat_id", KindI64)
	c[ColProd] = mk(ColProd, "sales", "prod_id", KindI64)
	c[ColSupplier] = mk(ColSupplier, "sales", "supplier_id", KindI64)
	c[ColMonth] = mk(ColMonth, "sales", "month", KindI64)
	c[ColDay] = mk(ColDay, "sales", "day", KindI64)
	c[ColQty] = mk(ColQty, "sales", "qty", KindI64)
	c[ColAmount] = mk(ColAmount, "sales", "amount", KindF64)
	c[ColCost] = mk(ColCost, "sales", "cost", KindF64)

	c[ColPProd] = mk(ColPProd, "products", "prod_id", KindI64)
	c[ColPCat] = mk(ColPCat, "products", "cat_id", KindI64)
	c[ColPSupplier] = mk(ColPSupplier, "products", "supplier_id", KindI64)
	c[ColBasePrice] = mk(ColBasePrice, "products", "base_price", KindF64)
	c[ColPackSize] = mk(ColPackSize, "products", "pack_size", KindF64)

	c[ColInID] = mk(ColInID, "inbound", "id", KindI64)
	c[ColInYear] = mk(ColInYear, "inbound", "year", KindI64)
	c[ColInTown] = mk(ColInTown, "inbound", "town_id", KindI64)
	c[ColInProd] = mk(ColInProd, "inbound", "prod_id", KindI64)
	c[ColInSupplier] = mk(ColInSupplier, "inbound", "supplier_id", KindI64)
	c[ColInMonth] = mk(ColInMonth, "inbound", "month", KindI64)
	c[ColInQty] = mk(ColInQty, "inbound", "qty", KindI64)
	c[ColInCost] = mk(ColInCost, "inbound", "cost", KindF64)
	return c
}()

// ColumnByID returns the catalog column.
func ColumnByID(id int) *Column { return catalog[id] }

// FindColumn resolves table.name or name to a catalog column.
func FindColumn(table, name string) (*Column, bool) {
	for _, c := range catalog {
		if c.Name == name && (table == "" || c.Table == table) {
			return c, true
		}
	}
	return nil, false
}

// Row is one materialized row addressed by global column id.
type Row interface {
	I64(colID int) int64
	F64(colID int) float64
}

// Table-local layout metadata shared by the columnar on-disk tables and the
// packed sample records.
type fieldSpec struct {
	colID int
	off   int // byte offset within a packed record (sample rows only)
	kind  ColKind
}

// Table names.
const (
	TblSales    = "sales"
	TblProducts = "products"
	TblInbound  = "inbound"
)

// Dimensions used by the generator and self-test.
const (
	NumYears   = 10
	NumTowns   = 180
	NumCats    = 8
	NumProds   = 2000
	NumSuppl   = 60
	FirstYear  = 2016
	SmallTowns = 12 // last 12 town ids are deliberately tiny groups
)

// StratumID encodes (year, town) into one id. Stratifying on both means every
// (year,town) combination gets its own guaranteed sample — small towns can
// never be drowned out by the big ones.
func StratumID(year, town int) int { return (year-FirstYear)*NumTowns + town }

// DecodeStratum is the inverse of StratumID.
func DecodeStratum(s int) (year, town int) {
	return FirstYear + s/NumTowns, s % NumTowns
}

// NumStrata is the fixed number of sampling strata.
const NumStrata = NumYears * NumTowns

// ZipfWeights builds normalized zipf-like weights (s=1.1) over n ids using
// the same deterministic formula everywhere (generator + tests).
func ZipfWeights(n int, s float64) []float64 {
	w := make([]float64, n)
	var sum float64
	for k := 1; k <= n; k++ {
		w[k-1] = 1.0 / math.Pow(float64(k), s)
		sum += w[k-1]
	}
	for i := range w {
		w[i] /= sum
	}
	return w
}
