package storage

import (
	"context"
	"fmt"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
)

// Every Put and WriteBatch in these benchmarks is durable: the engine fsyncs
// the WAL before it acknowledges a write, and there is no option to skip that.

// newBenchEngine opens an engine in a fresh temporary directory and closes it
// when the benchmark finishes. Close time is not measured.
func newBenchEngine(b *testing.B, opts Options) Engine {
	b.Helper()
	engine, err := NewEngine(b.TempDir(), opts)
	if err != nil {
		b.Fatalf("NewEngine: %v", err)
	}
	b.Cleanup(func() {
		if err := engine.Close(); err != nil {
			b.Errorf("Close: %v", err)
		}
	})
	return engine
}

// BenchmarkPut measures single-key durable Puts from one goroutine with
// sequential and uniformly random keys. MB/s counts key plus value bytes.
func BenchmarkPut(b *testing.B) {
	for _, order := range []string{"sequential", "random"} {
		for _, size := range benchutil.ValueSizes {
			b.Run(fmt.Sprintf("order=%s/value=%d", order, size), func(b *testing.B) {
				engine := newBenchEngine(b, DefaultOptions())
				values := benchutil.NewValues(size, benchutil.DefaultSeed)
				var keys benchutil.Distribution = benchutil.NewSequential(benchutil.MaxKeyIndex)
				if order == "random" {
					keys = benchutil.NewUniform(benchutil.MaxKeyIndex, benchutil.DefaultSeed)
				}
				ctx := context.Background()
				b.SetBytes(int64(benchutil.KeySize + size))
				for b.Loop() {
					if err := engine.Put(ctx, benchutil.Key(keys.Next()), values.Next()); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkGet_MemtableHit measures Gets of keys that are all in the active
// memtable, so no SSTable is touched.
func BenchmarkGet_MemtableHit(b *testing.B) {
	const n = 10_000
	engine := newBenchEngine(b, DefaultOptions())
	values := benchutil.NewValues(benchutil.ValueSize100, benchutil.DefaultSeed)
	ops := make([]Op, 0, n)
	for i := range uint64(n) {
		ops = append(ops, Op{Type: OpPut, Key: benchutil.Key(i), Value: values.Next()})
	}
	if err := engine.WriteBatch(context.Background(), ops); err != nil {
		b.Fatal(err)
	}
	keys := benchutil.NewUniform(n, benchutil.DefaultSeed)
	lookups := make([][]byte, 4096)
	for i := range lookups {
		lookups[i] = benchutil.Key(keys.Next())
	}
	i := 0
	for b.Loop() {
		if _, err := engine.Get(lookups[i&4095]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}
