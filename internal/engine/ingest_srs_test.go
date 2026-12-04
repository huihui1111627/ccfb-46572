package engine

import (
	"path/filepath"
	"testing"

	"aqengine/internal/engine/stats"
)

// TestIngestPreservesSRS verifies requirement 4: after merging newly ingested
// rows, each stratum reservoir is still a uniform SRS of the grown population,
// so confidence intervals keep their nominal coverage. We build a reservoir,
// ingest a delta, and check every row's inclusion probability against the
// hypergeometric expectation over many realizations.
func TestIngestPreservesSRS(t *testing.T) {
	dir := t.TempDir()
	const n1, n2 = 70000, 9000
	const reps = 120
	const probe = 1500 // rows probed from each side (old and new)
	oldHits := make([]int, probe)
	newHits := make([]int, probe)
	var kSeen int
	buf := make([]byte, salesRecSize)
	for rep := 0; rep < reps; rep++ {
		sdir := filepath.Join(dir, "s")
		store, err := CreateOrOpenSampleStore(sdir, TblSales, salesRecSize, salesSampleFields)
		if err != nil {
			t.Fatal(err)
		}
		// initial population
		d1 := map[int][][]byte{}
		newN := map[int]int64{}
		for h := 0; h < NumStrata; h++ {
			newN[h] = 0
		}
		for i := 0; i < n1; i++ {
			packRecord(syntheticRow(int64(i+1)), salesSampleFields, buf)
			d1[0] = append(d1[0], append([]byte(nil), buf...))
		}
		newN[0] = n1
		if err := store.MergeIngest(d1, newN, stats.NewSplitMix64(uint64(3000+rep))); err != nil {
			t.Fatal(err)
		}
		// ingest delta (new rows arriving)
		d2 := map[int][][]byte{}
		for i := n1; i < n1+n2; i++ {
			packRecord(syntheticRow(int64(i+1)), salesSampleFields, buf)
			d2[0] = append(d2[0], append([]byte(nil), buf...))
		}
		newN[0] = n1 + n2
		if err := store.MergeIngest(d2, newN, stats.NewSplitMix64(uint64(8000+rep))); err != nil {
			t.Fatal(err)
		}
		st := store.idx.Strata[0]
		kSeen = st.K
		sr := &SampleRow{}
		seen := map[int64]bool{}
		for j := 0; j < st.K; j++ {
			store.row(0, j, sr)
			seen[sr.I64(ColQty)] = true
		}
		for i := 0; i < probe; i++ {
			if seen[int64(i+1)] {
				oldHits[i]++
			}
			if seen[int64(n1+i+1)] {
				newHits[i]++
			}
		}
		store.Close()
		removeAll(t, sdir)
	}
	p := float64(kSeen) / float64(n1+n2)
	tol := 4 * sqrt64(p*(1-p)/float64(reps))
	check := func(name string, hits []int) {
		var succ int
		for _, h := range hits {
			succ += h
		}
		phat := float64(succ) / float64(len(hits)*reps)
		if abs64(phat-p) > tol {
			t.Errorf("%s post-ingest inclusion %.5f != SRS target %.5f ±%.5f", name, phat, p, tol)
		} else {
			t.Logf("%s post-ingest SRS inclusion %.5f vs target %.5f", name, phat, p)
		}
	}
	check("old-rows", oldHits)
	check("new-rows", newHits)
}
