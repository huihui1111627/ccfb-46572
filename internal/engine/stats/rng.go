package stats

import "math"

// SplitMix64 is a tiny deterministic PRNG (used so every shard/goroutine can
// derive an independent stream from one global seed).
type SplitMix64 struct {
	state uint64
}

func NewSplitMix64(seed uint64) *SplitMix64 {
	return &SplitMix64{state: seed}
}

func (r *SplitMix64) Uint64() uint64 {
	r.state += 0x9e3779b97f4a7c15
	z := r.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// Float64 returns a uniform value in [0,1).
func (r *SplitMix64) Float64() float64 {
	return float64(r.Uint64()>>11) / float64(uint64(1)<<53)
}

// Intn returns a uniform integer in [0,n). n must be positive.
func (r *SplitMix64) Intn(n int) int {
	if n <= 0 {
		panic("Intn with non-positive n")
	}
	return int(r.Uint64() % uint64(n))
}

// Exp returns an exponential deviate with mean 1.
func (r *SplitMix64) Exp() float64 {
	for {
		u := r.Float64()
		if u > 0 {
			return -math.Log(u)
		}
	}
}

// Perm returns a deterministic pseudo-random permutation of [0,n).
func (r *SplitMix64) Perm(n int) []int {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	for i := n - 1; i > 0; i-- {
		j := r.Intn(i + 1)
		p[i], p[j] = p[j], p[i]
	}
	return p
}

// PermSeed returns the first k elements of an independent permutation derived
// purely from (seed), so repeated calls with different seeds are independent
// without mutating shared RNG state.
func PermSeed(n, k int, seed uint64) []int {
	r := NewSplitMix64(seed)
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	if k > n {
		k = n
	}
	// partial Fisher-Yates over the last k positions
	for i := n - 1; i > n-1-k; i-- {
		j := r.Intn(i + 1)
		p[i], p[j] = p[j], p[i]
	}
	return p[n-k:]
}
