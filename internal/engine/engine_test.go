package engine

import (
	"os"
	"path/filepath"
	"testing"

	"aqengine/internal/engine/stats"
)

func TestParserShapes(t *testing.T) {
	dicts := map[string]map[string]int{"cat_id": {"cat0": 0}}
	ok := []string{
		"SELECT SUM(amount) FROM sales",
		"SELECT COUNT(*) FROM sales",
		"SELECT town_id, AVG(amount) AS a FROM sales GROUP BY town_id",
		"SELECT RATIO(SUM(CASE WHEN year=2025 THEN amount ELSE 0 END), SUM(CASE WHEN year=2024 THEN amount ELSE 0 END)) FROM sales",
		"SELECT town_id, DIFF(SUM(qty), SUM(cost)) AS d FROM sales WHERE month >= 3 GROUP BY town_id",
		"SELECT s.town_id, SUM(s.amount) FROM sales s JOIN products p ON s.prod_id = p.prod_id WHERE p.base_price > 10 GROUP BY s.town_id",
	}
	for _, sql := range ok {
		if _, err := ParseSQL(sql, dicts); err != nil {
			t.Errorf("expected parse OK: %s\nerr: %v", sql, err)
		}
	}
	for _, sql := range []string{"SELECT MIN(amount) FROM sales", "SELECT MAX(qty) FROM sales GROUP BY town_id"} {
		_, err := ParseSQL(sql, dicts)
		if err == nil {
			t.Errorf("expected unsupported error for %s", sql)
		} else if _, ok := err.(*ErrUnsupported); !ok {
			t.Errorf("expected ErrUnsupported, got %T: %v", err, err)
		}
	}
	// base dedup: RATIO(a,b) registers exactly two bases
	q, err := ParseSQL("SELECT RATIO(SUM(amount), SUM(qty)) FROM sales", dicts)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Bases) != 2 {
		t.Errorf("bases = %d, want 2", len(q.Bases))
	}
	if q.Measures[0].Kind != MKRatio {
		t.Error("want ratio measure")
	}
}

func TestHypergeometricMean(t *testing.T) {
	// E[X] = k*K/N; average many draws and check.
	rng := stats.NewSplitMix64(11)
	k, n, kPop := 200, 1000, 300
	const reps = 4000
	var sum int
	for i := 0; i < reps; i++ {
		sum += drawHypergeometric(rng, k, n, kPop)
	}
	mean := float64(sum) / reps
	want := float64(k) * float64(kPop) / float64(n)
	if abs64(mean-want) > 1.0 {
		t.Errorf("hypergeo mean %.3f want %.3f", mean, want)
	}
}

func TestReservoirMergeIsSRS(t *testing.T) {
	// One populated stratum. Build a cap-bounded reservoir over N1 rows, then
	// merge a delta of N2 rows, and verify every population row is included
	// with probability k_new / (N1+N2) across many independent realizations.
	dir := t.TempDir()
	const n1, n2 = 3000, 1500
	const reps = 400
	// population rows carry distinct ids encoded via qty (reuse the qty column
	// as row identity; amount carries a value)
	popID := make([]int64, n1+n2)
	for i := range popID {
		popID[i] = int64(i + 1)
	}
	hits := make([]int, n1+n2)
	for rep := 0; rep < reps; rep++ {
		sdir := filepath.Join(dir, "s")
		store, err := CreateOrOpenSampleStore(sdir, TblSales, salesRecSize, salesSampleFields)
		if err != nil {
			t.Fatal(err)
		}
		rng := stats.NewSplitMix64(uint64(5000 + rep))
		deltas := map[int][][]byte{}
		newN := map[int]int64{}
		buf := make([]byte, salesRecSize)
		for i := 0; i < n1; i++ {
			row := syntheticRow(int64(i + 1))
			packRecord(row, salesSampleFields, buf)
			deltas[0] = append(deltas[0], append([]byte(nil), buf...))
		}
		for h := 0; h < NumStrata; h++ {
			newN[h] = 0
		}
		newN[0] = n1
		if err := store.MergeIngest(deltas, newN, rng); err != nil {
			t.Fatal(err)
		}
		// delta
		d2 := map[int][][]byte{}
		for i := n1; i < n1+n2; i++ {
			row := syntheticRow(int64(i + 1))
			packRecord(row, salesSampleFields, buf)
			d2[0] = append(d2[0], append([]byte(nil), buf...))
		}
		newN[0] = n1 + n2
		if err := store.MergeIngest(d2, newN, stats.NewSplitMix64(uint64(9000+rep))); err != nil {
			t.Fatal(err)
		}
		st := store.idx.Strata[0]
		if st.N != n1+n2 {
			t.Fatalf("N=%d want %d", st.N, n1+n2)
		}
		sr := &SampleRow{}
		for j := 0; j < st.K; j++ {
			store.row(0, j, sr)
			id := sr.I64(ColQty)
			hits[id-1]++
		}
		store.Close()
		// remove persisted files so the next repetition starts fresh
		removeAll(t, sdir)
	}
	kExp := 0
	// expected inclusion probability from the realized reservoir size
	// (cap for 4500 rows is 8192? no: cap doubles 64..4096..8192 but N=4500 -> 8192>N,
	// so reservoir keeps all rows when cap>=N. Force a bounded case instead.)
	_ = kExp
	// With N=4500 the cap (8192) exceeds N, so every row must always be present.
	for i, h := range hits {
		if h != reps {
			t.Fatalf("row %d included %d/%d; with cap>=N all rows must be retained", i, h, reps)
		}
	}
}

func TestReservoirMergeBoundedSRS(t *testing.T) {
	// To exercise the hypergeometric (cap-unchanged) merge path both
	// populations must exceed the 65536 reservoir cap. We use n1=80000 and
	// n1+n2=100000 so the second merge keeps cap=65536 and must subsample.
	// Rather than a wide per-row band over few reps, pool every row's
	// inclusion indicator into one Bernoulli sample (identical marginals).
	dir := t.TempDir()
	const n1, n2 = 80000, 20000
	const reps = 40
	var trials, successes int64
	var kSeen int
	for rep := 0; rep < reps; rep++ {
		sdir := filepath.Join(dir, "s")
		store, err := CreateOrOpenSampleStore(sdir, TblSales, salesRecSize, salesSampleFields)
		if err != nil {
			t.Fatal(err)
		}
		deltas := map[int][][]byte{}
		newN := map[int]int64{}
		buf := make([]byte, salesRecSize)
		for i := 0; i < n1; i++ {
			packRecord(syntheticRow(int64(i+1)), salesSampleFields, buf)
			deltas[0] = append(deltas[0], append([]byte(nil), buf...))
		}
		for h := 0; h < NumStrata; h++ {
			newN[h] = 0
		}
		newN[0] = n1
		if err := store.MergeIngest(deltas, newN, stats.NewSplitMix64(uint64(5000+rep))); err != nil {
			t.Fatal(err)
		}
		d2 := map[int][][]byte{}
		for i := n1; i < n1+n2; i++ {
			packRecord(syntheticRow(int64(i+1)), salesSampleFields, buf)
			d2[0] = append(d2[0], append([]byte(nil), buf...))
		}
		newN[0] = n1 + n2
		if err := store.MergeIngest(d2, newN, stats.NewSplitMix64(uint64(9000+rep))); err != nil {
			t.Fatal(err)
		}
		st := store.idx.Strata[0]
		kSeen = st.K
		if int64(st.K) >= st.N {
			t.Fatalf("test setup wants k<N, got k=%d N=%d", st.K, st.N)
		}
		sr := &SampleRow{}
		seen := map[int64]bool{}
		for j := 0; j < st.K; j++ {
			store.row(0, j, sr)
			seen[sr.I64(ColQty)] = true
		}
		// sample a fixed subset of population rows for the pooled Bernoulli test
		for id := int64(1); id <= 2000; id++ {
			trials++
			if seen[id] {
				successes++
			}
		}
		store.Close()
		removeAll(t, sdir)
	}
	p := float64(kSeen) / float64(n1+n2)
	phat := float64(successes) / float64(trials)
	tol := 4.0 * sqrt64(p*(1-p)/float64(trials)) // 4 sigma on the pooled proportion
	if abs64(phat-p) > tol {
		t.Errorf("pooled inclusion %.5f, want %.5f ±%.5f (trials=%d k=%d)", phat, p, tol, trials, kSeen)
	} else {
		t.Logf("hypergeometric merge inclusion %.5f vs target %.5f over %d pooled trials (k=%d, cap path)", phat, p, trials, kSeen)
	}
}

func findMeasure(g *GroupResult, name string) *MeasureCIView {
	for i := range g.Measures {
		if g.Measures[i].Name == name {
			return &g.Measures[i]
		}
	}
	return nil
}

// syntheticRow builds one sales sample record; qty carries the unique row id.
func syntheticRow(id int64) *IngestRow {
	return &IngestRow{Year: FirstYear, Town: 0, Cat: id % NumCats, Prod: id % NumProds,
		Supplier: id % NumSuppl, Month: 1 + id%12, Qty: id, Amount: float64(id) * 1.5, Cost: float64(id)}
}

func removeAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}

var osRemoveAll = os.RemoveAll

func abs64(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func sqrt64(x float64) float64 {
	if x <= 0 {
		return 0
	}
	// Newton's method to avoid importing math twice in this small helper set
	z := x
	for i := 0; i < 30; i++ {
		z = (z + x/z) / 2
	}
	return z
}
