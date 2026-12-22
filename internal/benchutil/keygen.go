// Package benchutil holds deterministic workload generators and counters shared
// by the in-package microbenchmarks and the benchmark module in bench/. It uses
// only the standard library so the root module gains no dependencies.
package benchutil

import (
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"strconv"
)

// KeySize is the length in bytes of every generated key.
const KeySize = 16

// Value sizes used across the suite.
const (
	ValueSize16B = 16
	ValueSize100 = 100
	ValueSize1K  = 1024
	ValueSize4K  = 4096
)

// ValueSizes lists the standard value sizes in ascending order.
var ValueSizes = []int{ValueSize16B, ValueSize100, ValueSize1K, ValueSize4K}

// DefaultSeed is the fixed seed used when a benchmark does not pick its own.
const DefaultSeed uint64 = 0x5eed_0f_9e_2026

// keyPrefix is followed by a 12 digit zero padded decimal index, which keeps
// lexicographic order equal to numeric order and every key KeySize bytes long.
const keyPrefix = "user"

// MaxKeyIndex is the largest index that fits the fixed key format.
const MaxKeyIndex = 999_999_999_999

// Key returns a freshly allocated KeySize byte key for index i. A new slice is
// returned on every call because the engine keeps the caller's key slice.
func Key(i uint64) []byte {
	return AppendKey(make([]byte, 0, KeySize), i)
}

// AppendKey appends the key for index i to dst.
func AppendKey(dst []byte, i uint64) []byte {
	if i > MaxKeyIndex {
		panic(fmt.Sprintf("benchutil: key index %d exceeds %d", i, uint64(MaxKeyIndex)))
	}
	dst = append(dst, keyPrefix...)
	var digits [12]byte
	s := strconv.AppendUint(digits[:0], i, 10)
	for j := len(s); j < 12; j++ {
		dst = append(dst, '0')
	}
	return append(dst, s...)
}

// MissKey returns a key that sorts inside the key space of Key but is never
// produced by it, for negative lookups. It differs from Key(i) in its last byte.
func MissKey(i uint64) []byte {
	k := Key(i)
	k[KeySize-1] = 'x'
	return k
}

// Distribution draws key indexes in [0, n).
type Distribution interface {
	// Next returns the next index.
	Next() uint64
	// Name is a short label for reports.
	Name() string
}

// Sequential returns 0, 1, 2, ... wrapping at n.
type Sequential struct {
	n, next uint64
}

// NewSequential returns a Sequential distribution over n items.
func NewSequential(n uint64) *Sequential { return &Sequential{n: n} }

// Next implements Distribution.
func (s *Sequential) Next() uint64 {
	v := s.next
	s.next++
	if s.next >= s.n {
		s.next = 0
	}
	return v
}

// Name implements Distribution.
func (s *Sequential) Name() string { return "sequential" }

// Uniform draws indexes uniformly at random.
type Uniform struct {
	n   uint64
	rng *rand.Rand
}

// NewUniform returns a Uniform distribution over n items with a fixed seed.
func NewUniform(n, seed uint64) *Uniform {
	return &Uniform{n: n, rng: NewRand(seed)}
}

// Next implements Distribution.
func (u *Uniform) Next() uint64 { return u.rng.Uint64N(u.n) }

// Name implements Distribution.
func (u *Uniform) Name() string { return "uniform" }

// ZipfianConstant is the skew YCSB uses by default.
const ZipfianConstant = 0.99

// Zipfian draws indexes with a Zipfian distribution where index 0 is the most
// popular. It follows the generator in Gray et al., "Quickly Generating
// Billion-Record Synthetic Databases" (SIGMOD 1994), as used by YCSB.
type Zipfian struct {
	n                  uint64
	theta, alpha, eta  float64
	zetaN, halfPowTeta float64
	rng                *rand.Rand
}

// NewZipfian returns a Zipfian distribution over n items with skew theta in
// (0, 1) and a fixed seed. Construction is O(n) because it sums the zeta series.
func NewZipfian(n uint64, theta float64, seed uint64) *Zipfian {
	if n == 0 {
		panic("benchutil: zipfian needs at least one item")
	}
	if theta <= 0 || theta >= 1 {
		panic("benchutil: zipfian theta must be in (0, 1)")
	}
	zetaN := zeta(n, theta)
	zeta2 := zeta(2, theta)
	return &Zipfian{
		n:           n,
		theta:       theta,
		alpha:       1 / (1 - theta),
		zetaN:       zetaN,
		eta:         (1 - math.Pow(2/float64(n), 1-theta)) / (1 - zeta2/zetaN),
		halfPowTeta: 1 + math.Pow(0.5, theta),
		rng:         NewRand(seed),
	}
}

func zeta(n uint64, theta float64) float64 {
	var sum float64
	for i := uint64(1); i <= n; i++ {
		sum += 1 / math.Pow(float64(i), theta)
	}
	return sum
}

// Next implements Distribution.
func (z *Zipfian) Next() uint64 {
	u := z.rng.Float64()
	uz := u * z.zetaN
	if uz < 1 {
		return 0
	}
	if uz < z.halfPowTeta {
		return 1
	}
	v := uint64(float64(z.n) * math.Pow(z.eta*u-z.eta+1, z.alpha))
	if v >= z.n {
		v = z.n - 1
	}
	return v
}

// Name implements Distribution.
func (z *Zipfian) Name() string { return "zipfian" }

// ScrambledZipfian keeps the Zipfian popularity curve but spreads the popular
// items across the key space by hashing, so hot keys are not adjacent. YCSB
// hashes into a fixed 10^10 item space; this version hashes into n directly.
type ScrambledZipfian struct {
	z *Zipfian
}

// NewScrambledZipfian returns a scrambled Zipfian distribution over n items.
func NewScrambledZipfian(n uint64, theta float64, seed uint64) *ScrambledZipfian {
	return &ScrambledZipfian{z: NewZipfian(n, theta, seed)}
}

// Next implements Distribution.
func (s *ScrambledZipfian) Next() uint64 {
	return fnv64(s.z.Next()) % s.z.n
}

// Name implements Distribution.
func (s *ScrambledZipfian) Name() string { return "scrambled-zipfian" }

func fnv64(v uint64) uint64 {
	h := fnv.New64a()
	var b [8]byte
	for i := range b {
		b[i] = byte(v >> (8 * i))
	}
	_, _ = h.Write(b[:])
	return h.Sum64()
}

// NewDistribution builds a distribution by name: sequential, uniform, zipfian
// or scrambled-zipfian.
func NewDistribution(name string, n, seed uint64) (Distribution, error) {
	switch name {
	case "sequential":
		return NewSequential(n), nil
	case "uniform":
		return NewUniform(n, seed), nil
	case "zipfian":
		return NewZipfian(n, ZipfianConstant, seed), nil
	case "scrambled-zipfian":
		return NewScrambledZipfian(n, ZipfianConstant, seed), nil
	default:
		return nil, fmt.Errorf("benchutil: unknown distribution %q", name)
	}
}

// NewRand returns a PCG generator with a fixed seed derived from seed.
func NewRand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

// valuePoolSize is the size of the shared random buffer values are cut from.
const valuePoolSize = 1 << 20

// Values hands out pseudo-random, incompressible values of a fixed size. The
// returned slices share one read-only buffer, so callers must not modify them.
type Values struct {
	pool []byte
	size int
	rng  *rand.Rand
}

// NewValues returns a value source for values of size bytes with a fixed seed.
func NewValues(size int, seed uint64) *Values {
	rng := NewRand(seed)
	pool := make([]byte, valuePoolSize+size)
	for i := 0; i+8 <= len(pool); i += 8 {
		v := rng.Uint64()
		for j := range 8 {
			pool[i+j] = byte(v >> (8 * j))
		}
	}
	return &Values{pool: pool, size: size, rng: NewRand(seed + 1)}
}

// Next returns the next value.
func (v *Values) Next() []byte {
	off := v.rng.IntN(valuePoolSize)
	return v.pool[off : off+v.size : off+v.size]
}

// Size returns the configured value size.
func (v *Values) Size() int { return v.size }
