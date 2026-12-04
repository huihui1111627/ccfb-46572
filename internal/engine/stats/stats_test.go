package stats

import (
	"math"
	"testing"
)

func TestInvNormalKnownQuantiles(t *testing.T) {
	cases := []struct{ p, want float64 }{
		{0.5, 0},
		{0.975, 1.9599639845},
		{0.025, -1.9599639845},
		{0.995, 2.5758293035},
		{0.90, 1.2815515655},
		{0.01, -2.3263478740},
	}
	for _, c := range cases {
		got := InvNormal(c.p)
		if math.Abs(got-c.want) > 1e-7 {
			t.Errorf("InvNormal(%v)=%.8f want %.8f", c.p, got, c.want)
		}
	}
}

func TestBetaRoundTrip(t *testing.T) {
	// InverseBetai then Betai must recover the target probability. Iterating
	// over p (rather than x) stays inside the range the engine actually calls
	// with; p within ~eps of 1 is unrecoverable in float64 by construction.
	rng := NewSplitMix64(1)
	for i := 0; i < 80; i++ {
		a := 0.5 + rng.Float64()*30
		b := 0.5 + rng.Float64()*30
		p := 0.001 + rng.Float64()*0.998
		x := InverseBetai(a, b, p)
		back := Betai(x, a, b)
		if math.Abs(back-p) > 1e-8 {
			t.Errorf("beta round trip a=%.2f b=%.2f p=%.5f -> %.5f", a, b, p, back)
		}
	}
}

func TestTQuantileMonotoneAndNormalLimit(t *testing.T) {
	// df -> infinity converges to normal (looser band: t at df=1000 still has
	// a small finite-df correction)
	t1000 := TQuantile(1000, 0.975)
	want := InvNormal(0.975)
	if math.Abs(t1000-want) > 5e-3 {
		t.Errorf("t(1000)=%.5f want ~%.5f", t1000, want)
	}
	// heavier tails at small df: t(3) > z
	if TQuantile(3, 0.975) <= want {
		t.Error("t(3) should exceed normal quantile")
	}
	// symmetry
	if math.Abs(TQuantile(5, 0.25)+TQuantile(5, 0.75)) > 1e-9 {
		t.Error("t quantiles should be symmetric around 0.5")
	}
	// known table value: t(10, 0.975) = 2.2281
	if got := TQuantile(10, 0.975); math.Abs(got-2.2281) > 1e-3 {
		t.Errorf("t(10,0.975)=%.4f want 2.2281", got)
	}
}

func TestTTwoSided(t *testing.T) {
	// 95% two-sided at large df ~= 1.96
	v := TTwoSided(1e7, 0.95)
	if math.Abs(v-1.959964) > 1e-3 {
		t.Errorf("TTwoSided large df = %.5f", v)
	}
	v90 := TTwoSided(1e7, 0.90)
	if math.Abs(v90-1.644854) > 1e-3 {
		t.Errorf("TTwoSided 90 = %.5f", v90)
	}
}

func TestSplitMixDeterministic(t *testing.T) {
	a := NewSplitMix64(123)
	b := NewSplitMix64(123)
	for i := 0; i < 100; i++ {
		if a.Uint64() != b.Uint64() {
			t.Fatal("same seed diverged")
		}
	}
	c := NewSplitMix64(124)
	diff := false
	for i := 0; i < 10; i++ {
		if NewSplitMix64(123).Uint64() != c.Uint64() {
			diff = true
		}
	}
	if !diff {
		t.Error("different seeds produced identical streams")
	}
}

func TestSplitMixUniform(t *testing.T) {
	rng := NewSplitMix64(7)
	const n = 200000
	buckets := make([]int, 10)
	for i := 0; i < n; i++ {
		buckets[rng.Intn(10)]++
	}
	for _, c := range buckets {
		// expect ~20000 each; allow generous 5% band
		if c < n/10*95/100 || c > n/10*105/100 {
			t.Errorf("bucket count %d outside 5%% band of %d", c, n/10)
		}
	}
}
