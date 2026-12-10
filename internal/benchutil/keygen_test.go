package benchutil

import (
	"bytes"
	"math"
	"slices"
	"testing"
)

func TestKey_FixedWidthAndOrdered(t *testing.T) {
	prev := Key(0)
	for _, i := range []uint64{1, 9, 10, 99, 12345, MaxKeyIndex} {
		k := Key(i)
		if len(k) != KeySize {
			t.Fatalf("Key(%d) has length %d, want %d", i, len(k), KeySize)
		}
		if bytes.Compare(prev, k) >= 0 {
			t.Fatalf("Key order broken: %q >= %q", prev, k)
		}
		prev = k
	}
	if got := string(Key(42)); got != "user000000000042" {
		t.Errorf("Key(42) = %q", got)
	}
}

func TestKey_FreshSlicePerCall(t *testing.T) {
	a, b := Key(1), Key(1)
	a[0] = 'X'
	if b[0] == 'X' {
		t.Error("Key returned a shared slice")
	}
}

// TestMissKey_NeverCollides checks that miss keys share the key prefix but end
// in a non-digit, so no Key index can ever produce them.
func TestMissKey_NeverCollides(t *testing.T) {
	for _, i := range []uint64{0, 1, 999, MaxKeyIndex} {
		m, k := MissKey(i), Key(i)
		if len(m) != KeySize || !bytes.Equal(m[:KeySize-1], k[:KeySize-1]) {
			t.Fatalf("MissKey(%d) = %q does not share the prefix of %q", i, m, k)
		}
		if last := m[KeySize-1]; last >= '0' && last <= '9' {
			t.Fatalf("MissKey(%d) = %q ends in a digit", i, m)
		}
	}
}

func draw(d Distribution, n int) []uint64 {
	out := make([]uint64, n)
	for i := range out {
		out[i] = d.Next()
	}
	return out
}

func TestDistributions_DeterministicAndInRange(t *testing.T) {
	const items = 1000
	for _, name := range []string{"sequential", "uniform", "zipfian", "scrambled-zipfian"} {
		t.Run(name, func(t *testing.T) {
			d1, err := NewDistribution(name, items, DefaultSeed)
			if err != nil {
				t.Fatal(err)
			}
			d2, _ := NewDistribution(name, items, DefaultSeed)
			a, b := draw(d1, 5000), draw(d2, 5000)
			if !slices.Equal(a, b) {
				t.Fatal("same seed produced different sequences")
			}
			for _, v := range a {
				if v >= items {
					t.Fatalf("value %d out of range", v)
				}
			}
			if d1.Name() != name {
				t.Errorf("Name() = %q", d1.Name())
			}
		})
	}
	if _, err := NewDistribution("bogus", 10, 1); err == nil {
		t.Error("expected error for unknown distribution")
	}
}

func TestSequential_Wraps(t *testing.T) {
	if got := draw(NewSequential(3), 7); !slices.Equal(got, []uint64{0, 1, 2, 0, 1, 2, 0}) {
		t.Errorf("got %v", got)
	}
}

// TestZipfian_HeadFrequency checks the share of the most popular item against
// its theoretical probability 1 / zeta(n, theta).
func TestZipfian_HeadFrequency(t *testing.T) {
	const items, samples = 1000, 200_000
	z := NewZipfian(items, ZipfianConstant, DefaultSeed)
	counts := make([]int, items)
	for range samples {
		counts[z.Next()]++
	}
	want := 1 / zeta(items, ZipfianConstant)
	got := float64(counts[0]) / samples
	if math.Abs(got-want) > 0.01 {
		t.Errorf("P(item 0) = %.4f, want %.4f +- 0.01", got, want)
	}
	if counts[0] <= counts[1] || counts[1] <= counts[10] {
		t.Errorf("popularity not decreasing: %d %d %d", counts[0], counts[1], counts[10])
	}
}

func TestScrambledZipfian_SpreadsHotKeys(t *testing.T) {
	const items, samples = 1000, 100_000
	s := NewScrambledZipfian(items, ZipfianConstant, DefaultSeed)
	counts := make([]int, items)
	for range samples {
		counts[s.Next()]++
	}
	hottest := 0
	for i, c := range counts {
		if c > counts[hottest] {
			hottest = i
		}
	}
	if hottest == 0 {
		t.Error("hottest scrambled item is still index 0")
	}
	if float64(counts[hottest])/samples < 0.05 {
		t.Errorf("scrambling lost the skew: hottest share %.4f", float64(counts[hottest])/samples)
	}
}

func TestValues_SizeAndDeterminism(t *testing.T) {
	for _, size := range ValueSizes {
		a, b := NewValues(size, 7), NewValues(size, 7)
		for range 100 {
			va, vb := a.Next(), b.Next()
			if len(va) != size || cap(va) != size {
				t.Fatalf("value len/cap = %d/%d, want %d", len(va), cap(va), size)
			}
			if !bytes.Equal(va, vb) {
				t.Fatal("same seed produced different values")
			}
		}
	}
}
