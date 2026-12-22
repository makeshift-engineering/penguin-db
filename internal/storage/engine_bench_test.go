package storage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
)

// Every Put and WriteBatch in these benchmarks is durable: the engine fsyncs
// the WAL before it acknowledges a write, and there is no option to skip that.
// Data directories come from b.TempDir, so each benchmark run starts empty.

// benchDatasetKeys is the key count of the read benchmarks' dataset. With
// 100 byte values that is about 23 MB of user data: several flushed L0
// files, or about a dozen L1 files after compaction.
const benchDatasetKeys = 200_000

// newBenchEngine opens an engine in a fresh temporary directory and closes it
// when the benchmark finishes. Close is not measured.
func newBenchEngine(b *testing.B, opts Options) Engine {
	b.Helper()
	return openBenchEngine(b, b.TempDir(), opts)
}

func openBenchEngine(b *testing.B, dir string, opts Options) Engine {
	b.Helper()
	engine, err := NewEngine(dir, opts)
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

// writeBenchOptions returns DefaultOptions for benchmarks that write while
// background compaction may run, with one output file per compaction to avoid
// finding F1 (see benchutil.SingleOutputCompactionBytes).
func writeBenchOptions() Options {
	opts := DefaultOptions()
	opts.CompactionMaxSSTableSize = benchutil.SingleOutputCompactionBytes
	return opts
}

// loadSequential writes keys 0..n-1 with values of valueSize bytes in
// WriteBatches sized to a quarter of the memtable.
func loadSequential(b *testing.B, engine Engine, opts *Options, n uint64, valueSize int) {
	b.Helper()
	values := benchutil.NewValues(valueSize, benchutil.DefaultSeed)
	batch := int(opts.MaxMemTableSize / 4 / int64(benchutil.KeySize+valueSize+64))
	batch = max(batch, 1)
	ops := make([]Op, 0, batch)
	for i := range n {
		ops = append(ops, Op{Type: OpPut, Key: benchutil.Key(i), Value: values.Next()})
		if len(ops) == batch || i == n-1 {
			if err := engine.WriteBatch(context.Background(), ops); err != nil {
				b.Fatalf("load: %v", err)
			}
			ops = make([]Op, 0, batch)
		}
	}
}

// datasetLayout says where the benchmark dataset lives when the measured
// phase starts.
type datasetLayout int

const (
	// layoutL0 leaves every key in flushed, overlapping L0 files.
	layoutL0 datasetLayout = iota
	// layoutCompacted merges everything into non-overlapping L1 files.
	layoutCompacted
)

// openDataset loads n sequential keys, closes the engine so the memtable is
// flushed, and reopens it with an empty memtable. Background compaction is
// paused (CompactionThreshold is set out of reach) so the layout stays fixed
// while the benchmark runs.
func openDataset(b *testing.B, opts Options, n uint64, valueSize int, layout datasetLayout) *dbEngine {
	b.Helper()
	opts.CompactionThreshold = 1 << 30
	dir := b.TempDir()
	engine, err := NewEngine(dir, opts)
	if err != nil {
		b.Fatalf("NewEngine: %v", err)
	}
	loadSequential(b, engine, &opts, n, valueSize)
	if err := engine.Close(); err != nil {
		b.Fatalf("Close after load: %v", err)
	}
	de := openBenchEngine(b, dir, opts).(*dbEngine)
	if layout == layoutCompacted {
		compactAll(b, de)
	}
	return de
}

// compactAll runs one synchronous compaction of every L0 and L1 file, the
// same work the background worker does.
func compactAll(b *testing.B, de *dbEngine) {
	b.Helper()
	de.mu.Lock()
	if de.isCompacting {
		de.mu.Unlock()
		b.Fatal("compaction already running")
	}
	de.isCompacting = true
	inputs, ids, obsolete, err := de.collectCompactionInputs()
	if err != nil {
		de.isCompacting = false
		de.mu.Unlock()
		b.Fatalf("collect compaction inputs: %v", err)
	}
	segID := de.nextSegmentID
	de.nextSegmentID++
	de.mu.Unlock()
	if err := de.runAndRegisterCompaction(inputs, ids, segID, obsolete); err != nil {
		b.Fatalf("compaction: %v", err)
	}
}

// reportLayout records how many files each level holds.
func reportLayout(b *testing.B, de *dbEngine) {
	de.mu.RLock()
	l0, l1 := len(de.levels[levelZero]), len(de.levels[levelOne])
	de.mu.RUnlock()
	b.ReportMetric(float64(l0), "L0-files")
	b.ReportMetric(float64(l1), "L1-files")
}

// runConcurrent splits b.N operations across a fixed number of goroutines.
// newWorker is called once per goroutine before the timer starts and returns
// the function that performs one operation.
func runConcurrent(b *testing.B, workers int, newWorker func(id int) func()) {
	b.Helper()
	fns := make([]func(), workers)
	for i := range fns {
		fns[i] = newWorker(i)
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	b.ResetTimer()
	for _, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(b.N) {
				fn()
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
}

// BenchmarkPut measures single-key durable Puts from one goroutine with
// sequential and uniformly random keys. MB/s counts key plus value bytes.
func BenchmarkPut(b *testing.B) {
	for _, order := range []string{"sequential", "random"} {
		for _, size := range benchutil.ValueSizes {
			b.Run(fmt.Sprintf("order=%s/value=%d", order, size), func(b *testing.B) {
				engine := newBenchEngine(b, writeBenchOptions())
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

// BenchmarkPutParallel measures durable 100 byte Puts from a fixed number of
// writer goroutines. ns/op is wall time divided by total Puts, so lower means
// more aggregate throughput. fsyncs/op counts WAL group-commit fsyncs per Put
// as reported by the WAL itself. A fixed goroutine count is used instead of
// b.SetParallelism, which can only give multiples of GOMAXPROCS.
func BenchmarkPutParallel(b *testing.B) {
	for _, writers := range []int{1, 4, 16, 64} {
		b.Run(fmt.Sprintf("writers=%d", writers), func(b *testing.B) {
			var fsyncs atomic.Int64
			opts := writeBenchOptions()
			opts.WALOptions.SyncObserver = func(tickets, _ int) {
				if tickets > 0 {
					fsyncs.Add(1)
				}
			}
			engine := newBenchEngine(b, opts)
			ctx := context.Background()
			b.SetBytes(int64(benchutil.KeySize + benchutil.ValueSize100))
			runConcurrent(b, writers, func(id int) func() {
				seed := benchutil.DefaultSeed + uint64(id)
				keys := benchutil.NewUniform(benchutil.MaxKeyIndex, seed)
				values := benchutil.NewValues(benchutil.ValueSize100, seed)
				return func() {
					if err := engine.Put(ctx, benchutil.Key(keys.Next()), values.Next()); err != nil {
						b.Error(err)
					}
				}
			})
			b.ReportMetric(float64(fsyncs.Load())/float64(b.N), "fsyncs/op")
		})
	}
}

// BenchmarkWriteBatch measures one durable WriteBatch of 100 byte values per
// op, at several batch sizes. ns/key is the cost per key in the batch.
func BenchmarkWriteBatch(b *testing.B) {
	for _, size := range []int{1, 10, 100, 1000} {
		b.Run(fmt.Sprintf("ops=%d", size), func(b *testing.B) {
			engine := newBenchEngine(b, writeBenchOptions())
			values := benchutil.NewValues(benchutil.ValueSize100, benchutil.DefaultSeed)
			keys := benchutil.NewUniform(benchutil.MaxKeyIndex, benchutil.DefaultSeed)
			ctx := context.Background()
			b.SetBytes(int64(size * (benchutil.KeySize + benchutil.ValueSize100)))
			ops := make([]Op, size)
			for b.Loop() {
				for i := range ops {
					ops[i] = Op{Type: OpPut, Key: benchutil.Key(keys.Next()), Value: values.Next()}
				}
				if err := engine.WriteBatch(ctx, ops); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*size), "ns/key")
		})
	}
}

// lookupKeys pre-generates n keys so key formatting is not measured.
func lookupKeys(n int, keyspace uint64, miss bool) [][]byte {
	dist := benchutil.NewUniform(keyspace, benchutil.DefaultSeed+7)
	out := make([][]byte, n)
	for i := range out {
		if miss {
			out[i] = benchutil.MissKey(dist.Next())
		} else {
			out[i] = benchutil.Key(dist.Next())
		}
	}
	return out
}

const lookupMask = 1<<16 - 1

// BenchmarkGetHit measures Gets of present keys (100 byte values, uniform)
// from three layouts: all keys in the active memtable, all keys in flushed
// L0 files, and all keys in L1 after a full compaction. files-probed/op is the
// engine's own read amplification count.
func BenchmarkGetHit(b *testing.B) {
	cases := []struct {
		name string
		n    uint64
	}{
		{"memtable", 20_000},
		{"L0", benchDatasetKeys},
		{"compacted", benchDatasetKeys},
	}
	for _, tc := range cases {
		b.Run("where="+tc.name, func(b *testing.B) {
			metrics := &benchutil.CountingMetrics{}
			opts := DefaultOptions()
			opts.Metrics = metrics
			var de *dbEngine
			switch tc.name {
			case "memtable":
				opts.CompactionThreshold = 1 << 30
				de = newBenchEngine(b, opts).(*dbEngine)
				loadSequential(b, de, &opts, tc.n, benchutil.ValueSize100)
			case "L0":
				de = openDataset(b, opts, tc.n, benchutil.ValueSize100, layoutL0)
			default:
				de = openDataset(b, opts, tc.n, benchutil.ValueSize100, layoutCompacted)
			}
			reportLayout(b, de)
			keys := lookupKeys(lookupMask+1, tc.n, false)
			before := metrics.Snapshot()
			i := 0
			for b.Loop() {
				if _, err := de.Get(keys[i&lookupMask]); err != nil {
					b.Fatal(err)
				}
				i++
			}
			after := metrics.Snapshot()
			d := after.Sub(&before)
			b.ReportMetric(float64(d.FilesProbed)/float64(b.N), "files-probed/op")
		})
	}
}

// BenchmarkGetMiss measures Gets of absent keys that fall inside the key range
// of the L0 files, with the Bloom filter check on and off.
func BenchmarkGetMiss(b *testing.B) {
	for _, bloom := range []bool{true, false} {
		b.Run(fmt.Sprintf("bloom=%v", bloom), func(b *testing.B) {
			opts := DefaultOptions()
			opts.DisableBloomFilter = !bloom
			de := openDataset(b, opts, benchDatasetKeys, benchutil.ValueSize100, layoutL0)
			reportLayout(b, de)
			keys := lookupKeys(lookupMask+1, benchDatasetKeys, true)
			i := 0
			for b.Loop() {
				if _, err := de.Get(keys[i&lookupMask]); !errors.Is(err, ErrKeyNotFound) {
					b.Fatalf("expected ErrKeyNotFound, got %v", err)
				}
				i++
			}
		})
	}
}

// BenchmarkScanPrefix measures a full prefix scan returning 10, 1000 or
// 100000 rows from a compacted dataset of 200000 sequential keys. The prefix
// length picks the row count: user00000000001 matches keys 10-19, and so on.
func BenchmarkScanPrefix(b *testing.B) {
	cases := []struct {
		rows   int
		prefix string
	}{
		{10, "user00000000001"},
		{1000, "user000000001"},
		{100_000, "user0000001"},
	}
	for _, tc := range cases {
		b.Run(fmt.Sprintf("rows=%d", tc.rows), func(b *testing.B) {
			de := openDataset(b, DefaultOptions(), benchDatasetKeys, benchutil.ValueSize100, layoutCompacted)
			prefix := []byte(tc.prefix)
			for b.Loop() {
				iter, err := de.Scan(prefix)
				if err != nil {
					b.Fatal(err)
				}
				n := 0
				for iter.Valid() {
					iter.Next()
					n++
				}
				iter.Close()
				if n != tc.rows {
					b.Fatalf("scan returned %d rows, want %d", n, tc.rows)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*tc.rows), "ns/row")
		})
	}
}

// BenchmarkSnapshot measures creating and closing a snapshot, and the cost of
// an ordinary Get while 0 or 100 snapshots are open.
//
// Snapshot creation freezes the active memtable when it holds data, which
// rotates the WAL (fsync plus a manifest write) and queues a flush. The
// create=after-write case pays that cost on every iteration; the Put before
// each snapshot is excluded from the timing.
func BenchmarkSnapshot(b *testing.B) {
	b.Run("create=empty-memtable", func(b *testing.B) {
		engine := newBenchEngine(b, writeBenchOptions())
		for b.Loop() {
			snap, err := engine.Snapshot()
			if err != nil {
				b.Fatal(err)
			}
			snap.Close()
		}
	})
	b.Run("create=after-write", func(b *testing.B) {
		engine := newBenchEngine(b, writeBenchOptions())
		values := benchutil.NewValues(benchutil.ValueSize100, benchutil.DefaultSeed)
		ctx := context.Background()
		var i uint64
		for b.Loop() {
			b.StopTimer()
			if err := engine.Put(ctx, benchutil.Key(i), values.Next()); err != nil {
				b.Fatal(err)
			}
			i++
			b.StartTimer()
			snap, err := engine.Snapshot()
			if err != nil {
				b.Fatal(err)
			}
			snap.Close()
		}
	})
	for _, live := range []int{0, 100} {
		b.Run(fmt.Sprintf("get/live=%d", live), func(b *testing.B) {
			de := openDataset(b, DefaultOptions(), benchDatasetKeys, benchutil.ValueSize100, layoutCompacted)
			for range live {
				snap, err := de.Snapshot()
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(snap.Close)
			}
			keys := lookupKeys(lookupMask+1, benchDatasetKeys, false)
			i := 0
			for b.Loop() {
				if _, err := de.Get(keys[i&lookupMask]); err != nil {
					b.Fatal(err)
				}
				i++
			}
		})
	}
}

// mixedWorkers is the goroutine count for BenchmarkMixed.
const mixedWorkers = 16

// BenchmarkMixed runs Gets and durable 100 byte Puts from 16 goroutines over a
// preloaded keyspace of 200000 keys, uniform keys, with background flush and
// compaction enabled. ns/op is wall time per operation across all goroutines.
func BenchmarkMixed(b *testing.B) {
	for _, readPct := range []int{50, 95} {
		b.Run(fmt.Sprintf("read=%d%%", readPct), func(b *testing.B) {
			opts := writeBenchOptions()
			engine := newBenchEngine(b, opts)
			loadSequential(b, engine, &opts, benchDatasetKeys, benchutil.ValueSize100)
			ctx := context.Background()
			var writes atomic.Int64
			runConcurrent(b, mixedWorkers, func(id int) func() {
				seed := benchutil.DefaultSeed + uint64(id)*31
				keys := benchutil.NewUniform(benchDatasetKeys, seed)
				values := benchutil.NewValues(benchutil.ValueSize100, seed)
				mix := benchutil.NewRand(seed + 1)
				return func() {
					k := benchutil.Key(keys.Next())
					if mix.IntN(100) < readPct {
						if _, err := engine.Get(k); err != nil {
							b.Error(err)
						}
						return
					}
					if err := engine.Put(ctx, k, values.Next()); err != nil {
						b.Error(err)
					}
					writes.Add(1)
				}
			})
			b.ReportMetric(float64(writes.Load())/float64(b.N), "write-fraction")
		})
	}
}
