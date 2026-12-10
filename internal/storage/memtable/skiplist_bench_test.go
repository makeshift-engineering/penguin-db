package memtable

import (
	"math"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
)

// skipListBenchKeys bounds the list size so the insert benchmark measures a
// list of realistic memtable size (about 4 MiB of 100 byte values).
const skipListBenchKeys = 35_000

// BenchmarkSkipListInsert measures inserting uniformly random keys with 100
// byte values. A new list is started every skipListBenchKeys inserts, outside
// the timer, so the list never grows beyond memtable size.
func BenchmarkSkipListInsert(b *testing.B) {
	values := benchutil.NewValues(benchutil.ValueSize100, benchutil.DefaultSeed)
	keys := benchutil.NewUniform(benchutil.MaxKeyIndex, benchutil.DefaultSeed)
	list := NewSkipList(math.MaxInt64, 12)
	n := 0
	for b.Loop() {
		if n == skipListBenchKeys {
			b.StopTimer()
			list = NewSkipList(math.MaxInt64, 12)
			n = 0
			b.StartTimer()
		}
		if err := list.Put(benchutil.Key(keys.Next()), values.Next()); err != nil {
			b.Fatal(err)
		}
		n++
	}
}

// BenchmarkSkipListGet measures point lookups of present keys in a list
// holding skipListBenchKeys entries.
func BenchmarkSkipListGet(b *testing.B) {
	values := benchutil.NewValues(benchutil.ValueSize100, benchutil.DefaultSeed)
	list := NewSkipList(math.MaxInt64, 12)
	for i := range uint64(skipListBenchKeys) {
		if err := list.Put(benchutil.Key(i), values.Next()); err != nil {
			b.Fatal(err)
		}
	}
	dist := benchutil.NewUniform(skipListBenchKeys, benchutil.DefaultSeed)
	lookups := make([][]byte, 1<<16)
	for i := range lookups {
		lookups[i] = benchutil.Key(dist.Next())
	}
	i := 0
	for b.Loop() {
		if _, found, _, _ := list.Get(lookups[i&(1<<16-1)]); !found {
			b.Fatal("key not found")
		}
		i++
	}
}

// BenchmarkSkipListSeek measures positioning an iterator at a random key.
func BenchmarkSkipListSeek(b *testing.B) {
	values := benchutil.NewValues(benchutil.ValueSize100, benchutil.DefaultSeed)
	list := NewSkipList(math.MaxInt64, 12)
	for i := range uint64(skipListBenchKeys) {
		if err := list.Put(benchutil.Key(i), values.Next()); err != nil {
			b.Fatal(err)
		}
	}
	dist := benchutil.NewUniform(skipListBenchKeys, benchutil.DefaultSeed)
	lookups := make([][]byte, 1<<16)
	for i := range lookups {
		lookups[i] = benchutil.Key(dist.Next())
	}
	i := 0
	for b.Loop() {
		if it := list.NewIteratorAt(lookups[i&(1<<16-1)]); !it.Valid() {
			b.Fatal("iterator not valid")
		}
		i++
	}
}
