// Package datagen generates the local columnar test data: one big skewed
// sales fact table, a smaller inbound fact and a products dimension.
//
// The skew is deliberate and strong:
//   - towns follow a zipf(1.15) distribution, and the last 12 towns are
//     overridden to be genuinely tiny (their own strata, so they still get
//     samples)
//   - quantities are log-normal-like (exponential), so a handful of rows carry
//     most of the volume — variance estimation has to work for real
//   - category and product popularity are themselves skewed
package datagen

import (
	"fmt"
	"path/filepath"

	"aqengine/internal/engine"
	"aqengine/internal/engine/stats"
)

// Config controls a generation run.
type Config struct {
	Dir          string
	SalesRows    int64
	InboundRows  int64
	Seed         uint64
	ShardRows    int64
	Progress     func(stage string, done, total int64)
}

// Generate writes all three tables under cfg.Dir.
func Generate(cfg Config) error {
	if cfg.ShardRows == 0 {
		cfg.ShardRows = 1_000_000
	}
	rng := stats.NewSplitMix64(cfg.Seed)

	townW := zipf(engine.NumTowns, 1.15)
	catW := zipf(engine.NumCats, 0.9)
	prodW := zipf(engine.NumProds, 1.05)
	supW := zipf(engine.NumSuppl, 0.8)

	// products dimension first (small)
	if err := writeProducts(cfg); err != nil {
		return err
	}
	if err := writeSales(cfg, rng, townW, catW, prodW, supW); err != nil {
		return err
	}
	if err := writeInbound(cfg, rng, townW, prodW, supW); err != nil {
		return err
	}
	return nil
}

func zipf(n int, s float64) []float64 {
	// reuse the engine's deterministic weights
	return engine.ZipfWeights(n, s)
}

func writeProducts(cfg Config) error {
	dir := filepath.Join(cfg.Dir, "products")
	fields := []engine.Field{
		{ColID: engine.ColPProd, Kind: engine.KindI64},
		{ColID: engine.ColPCat, Kind: engine.KindI64},
		{ColID: engine.ColPSupplier, Kind: engine.KindI64},
		{ColID: engine.ColBasePrice, Kind: engine.KindF64},
		{ColID: engine.ColPackSize, Kind: engine.KindF64},
	}
	tw, err := engine.NewTableWriter(dir, engine.TblProducts, fields)
	if err != nil {
		return err
	}
	rng := stats.NewSplitMix64(cfg.Seed ^ 0x7070)
	for pid := 0; pid < engine.NumProds; pid++ {
		cat := weightedPick(rng, engine.NumCats, 0.7)
		sup := weightedPick(rng, engine.NumSuppl, 0.6)
		base := 20 + rng.Exp()*45 // 20.. heavy tail
		pack := float64(1 + rng.Intn(20))
		tw.AppendI64(engine.ColPProd, int64(pid))
		tw.AppendI64(engine.ColPCat, int64(cat))
		tw.AppendI64(engine.ColPSupplier, int64(sup))
		tw.AppendF64(engine.ColBasePrice, base)
		tw.AppendF64(engine.ColPackSize, pack)
		if err := tw.RowComplete(cfg.ShardRows); err != nil {
			return err
		}
	}
	return tw.Close()
}

func writeSales(cfg Config, rng *stats.SplitMix64, townW, catW, prodW, supW []float64) error {
	dir := filepath.Join(cfg.Dir, "sales")
	fields := []engine.Field{
		{ColID: engine.ColID, Kind: engine.KindI64},
		{ColID: engine.ColYear, Kind: engine.KindI64},
		{ColID: engine.ColTown, Kind: engine.KindI64},
		{ColID: engine.ColCat, Kind: engine.KindI64},
		{ColID: engine.ColProd, Kind: engine.KindI64},
		{ColID: engine.ColSupplier, Kind: engine.KindI64},
		{ColID: engine.ColMonth, Kind: engine.KindI64},
		{ColID: engine.ColDay, Kind: engine.KindI64},
		{ColID: engine.ColQty, Kind: engine.KindI64},
		{ColID: engine.ColAmount, Kind: engine.KindF64},
		{ColID: engine.ColCost, Kind: engine.KindF64},
	}
	tw, err := engine.NewTableWriter(dir, engine.TblSales, fields)
	if err != nil {
		return err
	}
	var id int64
	for id = 1; id <= cfg.SalesRows; id++ {
		year := engine.FirstYear + rng.Intn(engine.NumYears)
		town := pickWeighted(rng, townW)
		// last SmallTowns towns: force a tiny arrival probability instead of
		// their zipf weight, so their strata stay small
		if town >= engine.NumTowns-engine.SmallTowns {
			if rng.Float64() > 0.02 {
				town = rng.Intn(engine.NumTowns - engine.SmallTowns)
			}
		}
		cat := pickWeighted(rng, catW)
		prod := pickWeighted(rng, prodW)
		sup := pickWeighted(rng, supW)
		month := 1 + rng.Intn(12)
		day := 1 + rng.Intn(28)

		// exponential quantity: most orders small, some large. The bulk tail is
		// kept in a realistic range (a few times the typical order, not 50x) so
		// within-stratum skewness stays around 2-3, where classical sampling
		// intervals hold their nominal coverage.
		qty := 1 + int(rng.Exp()*8)
		if rng.Float64() < 0.02 { // 2% bulk orders, bounded multiple
			qty += 20 + rng.Intn(80)
		}
		// category/town effects + drift + seasonality + noise
		basePrice := 25 + float64(cat)*7 + rng.Exp()*12
		yearDrift := 1 + 0.035*float64(year-engine.FirstYear)
		seasonal := 1 + 0.25*sinMonth(month)
		unit := basePrice * yearDrift * seasonal * (0.92 + rng.Float64()*0.16)
		amount := float64(qty) * unit
		cost := amount * (0.72 + rng.Float64()*0.12)

		tw.AppendI64(engine.ColID, id)
		tw.AppendI64(engine.ColYear, int64(year))
		tw.AppendI64(engine.ColTown, int64(town))
		tw.AppendI64(engine.ColCat, int64(cat))
		tw.AppendI64(engine.ColProd, int64(prod))
		tw.AppendI64(engine.ColSupplier, int64(sup))
		tw.AppendI64(engine.ColMonth, int64(month))
		tw.AppendI64(engine.ColDay, int64(day))
		tw.AppendI64(engine.ColQty, int64(qty))
		tw.AppendF64(engine.ColAmount, amount)
		tw.AppendF64(engine.ColCost, cost)
		if err := tw.RowComplete(cfg.ShardRows); err != nil {
			return err
		}
		if cfg.Progress != nil && id&((1<<19)-1) == 0 {
			cfg.Progress("sales", id, cfg.SalesRows)
		}
	}
	if cfg.Progress != nil {
		cfg.Progress("sales", cfg.SalesRows, cfg.SalesRows)
	}
	return tw.Close()
}

func writeInbound(cfg Config, rng *stats.SplitMix64, townW, prodW, supW []float64) error {
	dir := filepath.Join(cfg.Dir, "inbound")
	fields := []engine.Field{
		{ColID: engine.ColInID, Kind: engine.KindI64},
		{ColID: engine.ColInYear, Kind: engine.KindI64},
		{ColID: engine.ColInTown, Kind: engine.KindI64},
		{ColID: engine.ColInProd, Kind: engine.KindI64},
		{ColID: engine.ColInSupplier, Kind: engine.KindI64},
		{ColID: engine.ColInMonth, Kind: engine.KindI64},
		{ColID: engine.ColInQty, Kind: engine.KindI64},
		{ColID: engine.ColInCost, Kind: engine.KindF64},
	}
	tw, err := engine.NewTableWriter(dir, engine.TblInbound, fields)
	if err != nil {
		return err
	}
	for id := int64(1); id <= cfg.InboundRows; id++ {
		year := engine.FirstYear + rng.Intn(engine.NumYears)
		town := pickWeighted(rng, townW)
		prod := pickWeighted(rng, prodW)
		sup := pickWeighted(rng, supW)
		month := 1 + rng.Intn(12)
		qty := 5 + int(rng.Exp()*20)
		if rng.Float64() < 0.01 {
			qty += 200 + rng.Intn(1800)
		}
		unitCost := 15 + rng.Exp()*10
		cost := float64(qty) * unitCost
		tw.AppendI64(engine.ColInID, id)
		tw.AppendI64(engine.ColInYear, int64(year))
		tw.AppendI64(engine.ColInTown, int64(town))
		tw.AppendI64(engine.ColInProd, int64(prod))
		tw.AppendI64(engine.ColInSupplier, int64(sup))
		tw.AppendI64(engine.ColInMonth, int64(month))
		tw.AppendI64(engine.ColInQty, int64(qty))
		tw.AppendF64(engine.ColInCost, cost)
		if err := tw.RowComplete(cfg.ShardRows); err != nil {
			return err
		}
		if cfg.Progress != nil && id&((1<<19)-1) == 0 {
			cfg.Progress("inbound", id, cfg.InboundRows)
		}
	}
	if cfg.Progress != nil {
		cfg.Progress("inbound", cfg.InboundRows, cfg.InboundRows)
	}
	return tw.Close()
}

func pickWeighted(rng *stats.SplitMix64, w []float64) int {
	u := rng.Float64()
	var cum float64
	for i, x := range w {
		cum += x
		if u < cum {
			return i
		}
	}
	return len(w) - 1
}

// weightedPick is a milder skew used inside the small products dimension.
func weightedPick(rng *stats.SplitMix64, n int, s float64) int {
	w := engine.ZipfWeights(n, s)
	return pickWeighted(rng, w)
}

func sinMonth(m int) float64 {
	// spring plowing + autumn fertilizer peaks
	switch {
	case m >= 3 && m <= 5:
		return 1.0
	case m >= 9 && m <= 10:
		return 0.8
	case m == 12 || m <= 1:
		return -0.6
	default:
		return -0.1
	}
}

var _ = fmt.Sprintf
