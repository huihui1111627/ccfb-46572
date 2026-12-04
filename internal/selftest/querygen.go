// Package selftest validates the approximate engine against exact results:
// it generates hundreds of random queries over the skewed data, runs both the
// approximate and exact engines, and checks how often the exact value falls
// inside the advertised confidence interval.
package selftest

import (
	"fmt"

	"aqengine/internal/engine/stats"
)

// QueryGen produces deterministic random but deliberately diverse SQL.
type QueryGen struct {
	rng *stats.SplitMix64
}

func NewQueryGen(seed uint64) *QueryGen {
	return &QueryGen{rng: stats.NewSplitMix64(seed)}
}

// Query is one generated test case.
type Query struct {
	SQL      string
	Kind     string // for the report: groupby / filter / ratio / diff / join / ...
	SmallDim bool   // query includes a small-population grouping (small towns / rare cats)
}

// Generate returns n queries spanning every supported shape.
func (g *QueryGen) Generate(n int) []Query {
	out := make([]Query, 0, n)
	// fixed canonical suite first: guarantees every shape appears
	canonical := []Query{
		{SQL: "SELECT SUM(amount) FROM sales", Kind: "plain_total"},
		{SQL: "SELECT COUNT(*) FROM sales", Kind: "plain_total"},
		{SQL: "SELECT AVG(amount) FROM sales", Kind: "avg"},
		{SQL: "SELECT town_id, SUM(amount) AS amt FROM sales GROUP BY town_id", Kind: "groupby_town", SmallDim: true},
		{SQL: "SELECT year, town_id, SUM(amount) AS amt FROM sales GROUP BY year, town_id", Kind: "groupby_year_town", SmallDim: true},
		{SQL: "SELECT cat_id, SUM(qty) AS q FROM sales GROUP BY cat_id", Kind: "groupby_cat"},
		{SQL: "SELECT supplier_id, SUM(amount) AS a FROM sales GROUP BY supplier_id", Kind: "groupby_sup"},
		{SQL: "SELECT month, AVG(qty) AS aq FROM sales GROUP BY month", Kind: "groupby_avg"},
		{
			SQL:  "SELECT town_id, RATIO(SUM(CASE WHEN year = 2025 THEN amount ELSE 0 END), SUM(CASE WHEN year = 2024 THEN amount ELSE 0 END)) AS yoy FROM sales GROUP BY town_id",
			Kind: "ratio_yoy_grouped", SmallDim: true,
		},
		{
			SQL:  "SELECT RATIO(SUM(CASE WHEN year = 2025 THEN amount ELSE 0 END), SUM(CASE WHEN year = 2024 THEN amount ELSE 0 END)) AS yoy FROM sales",
			Kind: "ratio_yoy_total",
		},
		{
			SQL:  "SELECT town_id, DIFF(SUM(CASE WHEN year = 2025 THEN amount ELSE 0 END), SUM(CASE WHEN year = 2024 THEN amount ELSE 0 END)) AS d FROM sales GROUP BY town_id",
			Kind: "diff_yoy_grouped", SmallDim: true,
		},
		{
			SQL:  "SELECT SUM(CASE WHEN year = 2025 THEN amount ELSE 0 END) AS cur FROM sales",
			Kind: "filter_case_total",
		},
		{SQL: "SELECT town_id, SUM(amount) AS a FROM sales WHERE cat_id = 0 GROUP BY town_id", Kind: "filter_groupby", SmallDim: true},
		{SQL: "SELECT cat_id, SUM(amount) AS a FROM sales WHERE amount > 500 GROUP BY cat_id", Kind: "filter_measure"},
		{SQL: "SELECT town_id, COUNT(*) AS c FROM sales WHERE month >= 3 AND month <= 5 GROUP BY town_id", Kind: "filter_count_groupby", SmallDim: true},
		{SQL: "SELECT p.cat_id, SUM(s.amount) AS a FROM sales s JOIN products p ON s.prod_id = p.prod_id GROUP BY p.cat_id", Kind: "join_dim_groupby"},
		{SQL: "SELECT SUM(s.amount) AS a FROM sales s JOIN products p ON s.prod_id = p.prod_id WHERE p.base_price > 50", Kind: "join_dim_filter"},
		{
			SQL:  "SELECT s.town_id, RATIO(SUM(s.amount), SUM(s.qty)) AS arpu FROM sales s WHERE s.year = 2025 GROUP BY s.town_id",
			Kind: "ratio_derived_grouped", SmallDim: true,
		},
		{SQL: "SELECT year, SUM(qty) AS q FROM sales WHERE town_id >= 168 GROUP BY year", Kind: "small_town_filter", SmallDim: true},
		{SQL: "SELECT cat_id, supplier_id, SUM(amount) AS a FROM sales GROUP BY cat_id, supplier_id", Kind: "groupby_two_dims"},
		{SQL: "SELECT town_id, MIN(amount) FROM sales GROUP BY town_id", Kind: "unsupported_min"},
		{SQL: "SELECT MAX(qty) FROM sales", Kind: "unsupported_max"},
	}
	out = append(out, canonical...)
	for len(out) < n {
		out = append(out, g.randomOne())
	}
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func (g *QueryGen) randomOne() Query {
	r := g.rng
	switch r.Intn(10) {
	case 0:
		return Query{SQL: fmt.Sprintf("SELECT SUM(amount) FROM sales WHERE cat_id = %d", r.Intn(8)), Kind: "filter_total"}
	case 1:
		return Query{SQL: fmt.Sprintf("SELECT town_id, SUM(amount) AS a FROM sales WHERE year = %d GROUP BY town_id", 2016+r.Intn(10)), Kind: "groupby_town", SmallDim: true}
	case 2:
		return Query{SQL: fmt.Sprintf("SELECT cat_id, AVG(amount) AS a FROM sales WHERE supplier_id = %d GROUP BY cat_id", r.Intn(60)), Kind: "filter_groupby"}
	case 3:
		y1, y2 := 2024, 2025
		return Query{
			SQL:  fmt.Sprintf("SELECT town_id, RATIO(SUM(CASE WHEN year = %d THEN amount ELSE 0 END), SUM(CASE WHEN year = %d THEN amount ELSE 0 END)) AS yoy FROM sales GROUP BY town_id", y2, y1),
			Kind: "ratio_yoy_grouped", SmallDim: true,
		}
	case 4:
		return Query{
			SQL:  fmt.Sprintf("SELECT DIFF(SUM(CASE WHEN year = 2025 THEN qty ELSE 0 END), SUM(CASE WHEN year = 2024 THEN qty ELSE 0 END)) AS d FROM sales WHERE town_id = %d", r.Intn(180)),
			Kind: "diff_yoy_filtered", SmallDim: r.Intn(180) >= 168,
		}
	case 5:
		// rare small town only: hardest small-group case
		town := 168 + r.Intn(12)
		return Query{SQL: fmt.Sprintf("SELECT year, SUM(amount) AS a FROM sales WHERE town_id = %d GROUP BY year", town), Kind: "small_town_groupby", SmallDim: true}
	case 6:
		return Query{SQL: fmt.Sprintf("SELECT p.cat_id, SUM(s.qty) AS q FROM sales s JOIN products p ON s.prod_id = p.prod_id WHERE s.year = %d GROUP BY p.cat_id", 2020+r.Intn(6)), Kind: "join_dim_groupby"}
	case 7:
		return Query{SQL: fmt.Sprintf("SELECT month, COUNT(*) AS c FROM sales WHERE amount >= 0 AND amount <= 1000 GROUP BY month"), Kind: "filter_count"}
	case 8:
		return Query{SQL: fmt.Sprintf("SELECT supplier_id, SUM(amount * qty) AS a FROM sales WHERE year >= %d GROUP BY supplier_id", 2020+r.Intn(5)), Kind: "expr_measure"}
	default:
		return Query{SQL: fmt.Sprintf("SELECT cat_id, town_id, SUM(qty) AS q FROM sales WHERE month = %d GROUP BY cat_id, town_id", 1+r.Intn(12)), Kind: "groupby_two_dims", SmallDim: true}
	}
}
