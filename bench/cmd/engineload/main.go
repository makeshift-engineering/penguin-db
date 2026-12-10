// Command engineload drives the embedded penguin storage engine with a
// configurable mix of Puts and Gets and reports throughput, latency
// percentiles, and engine counters (fsyncs, flushes, compactions, stalls,
// read amplification).
//
// Every acknowledged write is fsynced: the engine has no non-durable mode.
// Use -group-commit=false to force one WAL fsync per write ticket.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

type config struct {
	dataRoot            string
	outDir              string
	label               string
	concurrency         int
	duration            time.Duration
	ops                 int64
	keys                uint64
	preload             uint64
	preloadBatch        int
	dist                string
	valueSize           int
	readRatio           float64
	batch               int
	groupCommit         bool
	memtable            int64
	maxSSTable          uint64
	maxImm              int
	compactionThreshold int
	bloomBits           int
	noBloom             bool
	seed                uint64
	keep                bool
}

func parseFlags() config {
	var c config
	flag.StringVar(&c.dataRoot, "data-root", os.TempDir(), "directory under which a fresh data directory is created for this run")
	flag.StringVar(&c.outDir, "out", "", "if set, write summary.txt and latency CDF CSVs here")
	flag.StringVar(&c.label, "label", "engineload", "label for this run, used in output file names")
	flag.IntVar(&c.concurrency, "concurrency", 1, "number of client goroutines")
	flag.DurationVar(&c.duration, "duration", 0, "run for this long (0 means use -ops)")
	flag.Int64Var(&c.ops, "ops", 10000, "total operations when -duration is 0")
	flag.Uint64Var(&c.keys, "keys", 100000, "size of the key space")
	flag.Uint64Var(&c.preload, "preload", 0, "keys 0..preload-1 are written before the measured phase")
	flag.IntVar(&c.preloadBatch, "preload-batch", 1000, "WriteBatch size used for preloading")
	flag.StringVar(&c.dist, "dist", "uniform", "key distribution: sequential, uniform, zipfian, scrambled-zipfian")
	flag.IntVar(&c.valueSize, "value-size", benchutil.ValueSize100, "value size in bytes")
	flag.Float64Var(&c.readRatio, "read-ratio", 0, "fraction of operations that are Gets")
	flag.IntVar(&c.batch, "batch", 1, "operations per WriteBatch for writes")
	flag.BoolVar(&c.groupCommit, "group-commit", true, "false sets WAL BatchSizeBytes to 1, forcing one fsync per write ticket")
	flag.Int64Var(&c.memtable, "memtable", storage.DefaultOptions().MaxMemTableSize, "MaxMemTableSize in bytes")
	flag.Uint64Var(&c.maxSSTable, "max-sstable", benchutil.SingleOutputCompactionBytes, "CompactionMaxSSTableSize in bytes (default avoids finding F1; the engine default is 2 MiB)")
	flag.IntVar(&c.maxImm, "max-imm", storage.DefaultOptions().MaxImmMemtables, "MaxImmMemtables")
	flag.IntVar(&c.compactionThreshold, "compaction-threshold", storage.DefaultOptions().CompactionThreshold, "L0 files that trigger compaction")
	flag.IntVar(&c.bloomBits, "bloom-bits", 0, "Bloom bits per key (0 keeps the default of 10)")
	flag.BoolVar(&c.noBloom, "no-bloom", false, "skip Bloom filter checks on reads")
	flag.Uint64Var(&c.seed, "seed", benchutil.DefaultSeed, "base seed for key and value generators")
	flag.BoolVar(&c.keep, "keep", false, "keep the data directory after the run")
	flag.Parse()
	return c
}

func main() {
	log.SetFlags(0)
	c := parseFlags()
	if err := run(&c, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func run(c *config, stdout io.Writer) error {
	if c.concurrency < 1 || c.batch < 1 || c.keys == 0 {
		return errors.New("concurrency, batch and keys must be positive")
	}
	if c.preload > c.keys {
		return errors.New("preload cannot exceed keys")
	}
	dir, err := os.MkdirTemp(c.dataRoot, "penguin-engineload-")
	if err != nil {
		return err
	}
	if !c.keep {
		defer os.RemoveAll(dir)
	}

	metrics := &benchutil.CountingMetrics{}
	opts := storage.DefaultOptions()
	opts.MaxMemTableSize = c.memtable
	opts.CompactionMaxSSTableSize = c.maxSSTable
	opts.MaxImmMemtables = c.maxImm
	opts.CompactionThreshold = c.compactionThreshold
	opts.BloomBitsPerKey = c.bloomBits
	opts.DisableBloomFilter = c.noBloom
	opts.Metrics = metrics
	opts.WALOptions.SyncObserver = metrics.ObserveWALSync
	if !c.groupCommit {
		opts.WALOptions.BatchSizeBytes = 1
	}

	engine, err := storage.NewEngine(dir, opts)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = engine.Close()
		}
	}()

	if c.preload > 0 {
		if err := preload(engine, c); err != nil {
			return fmt.Errorf("preload: %w", err)
		}
	}

	before := metrics.Snapshot()
	var writes, reads, misses, userBytes atomic.Int64
	var writeLat, readLat latency.Recorder
	var opsLeft atomic.Int64
	opsLeft.Store(c.ops)
	deadline := time.Time{}
	if c.duration > 0 {
		deadline = time.Now().Add(c.duration)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, c.concurrency)
	start := time.Now()
	for w := range c.concurrency {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			seed := c.seed + uint64(worker)*7919
			keys, err := benchutil.NewDistribution(c.dist, c.keys, seed)
			if err != nil {
				errCh <- err
				return
			}
			values := benchutil.NewValues(c.valueSize, seed+1)
			mix := benchutil.NewRand(seed + 2)
			wl, rl := writeLat.NewWorker(), readLat.NewWorker()
			ops := make([]storage.Op, c.batch)
			for {
				if c.duration > 0 {
					if time.Now().After(deadline) {
						return
					}
				} else if opsLeft.Add(-1) < 0 {
					return
				}
				if c.readRatio > 0 && mix.Float64() < c.readRatio {
					k := benchutil.Key(keys.Next())
					t0 := latency.Now()
					_, err := engine.Get(k)
					rl.Since(t0)
					switch {
					case errors.Is(err, storage.ErrKeyNotFound):
						misses.Add(1)
					case err != nil:
						errCh <- err
						return
					}
					reads.Add(1)
					continue
				}
				var n int64
				for i := range ops {
					ops[i] = storage.Op{Type: storage.OpPut, Key: benchutil.Key(keys.Next()), Value: values.Next()}
					n += int64(benchutil.KeySize + c.valueSize)
				}
				t0 := latency.Now()
				err := engine.WriteBatch(context.Background(), ops)
				wl.Since(t0)
				if err != nil {
					errCh <- err
					return
				}
				writes.Add(int64(c.batch))
				userBytes.Add(n)
			}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	close(errCh)
	if err := <-errCh; err != nil {
		return err
	}
	after := metrics.Snapshot()
	measured := after.Sub(&before)

	closeStart := time.Now()
	if err := engine.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	closed = true
	closeTime := time.Since(closeStart)

	var b strings.Builder
	fmt.Fprintf(&b, "label=%s\n", c.label)
	fmt.Fprintf(&b, "latency_clock_resolution=%v\n", latency.ClockResolution())
	fmt.Fprintf(&b, "durability=every acknowledged write fsynced; group_commit=%v (WAL BatchSizeBytes=%d)\n", c.groupCommit, opts.WALOptions.BatchSizeBytes)
	fmt.Fprintf(&b, "config: concurrency=%d dist=%s keys=%d preload=%d value_size=%d read_ratio=%.2f batch=%d memtable=%d max_sstable=%d max_imm=%d compaction_threshold=%d bloom_bits=%d no_bloom=%v seed=%d\n",
		c.concurrency, c.dist, c.keys, c.preload, c.valueSize, c.readRatio, c.batch, c.memtable, c.maxSSTable, c.maxImm, c.compactionThreshold, c.bloomBits, c.noBloom, c.seed)
	total := writes.Load() + reads.Load()
	fmt.Fprintf(&b, "elapsed=%v ops=%d ops_per_sec=%.1f writes=%d reads=%d read_misses=%d\n",
		elapsed.Round(time.Millisecond), total, float64(total)/elapsed.Seconds(), writes.Load(), reads.Load(), misses.Load())
	fmt.Fprintf(&b, "write_mb_per_sec=%.2f (user bytes)\n", float64(userBytes.Load())/elapsed.Seconds()/1e6)
	fmt.Fprintf(&b, "write_latency (per WriteBatch call): %s\n", writeLat.Summarize())
	fmt.Fprintf(&b, "read_latency (per Get): %s\n", readLat.Summarize())
	fmt.Fprintf(&b, "close_time=%v (final flush, not included above)\n", closeTime.Round(time.Millisecond))
	fmt.Fprintf(&b, "-- engine counters for the measured phase --\n%s", measured.Summary(userBytes.Load()))
	if _, err := io.WriteString(stdout, b.String()); err != nil {
		return err
	}

	if c.outDir != "" {
		if err := os.MkdirAll(c.outDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(c.outDir, c.label+".summary.txt"), []byte(b.String()), 0o644); err != nil {
			return err
		}
		for name, rec := range map[string]*latency.Recorder{"write": &writeLat, "read": &readLat} {
			f, err := os.Create(filepath.Join(c.outDir, c.label+"."+name+"-cdf.csv"))
			if err != nil {
				return err
			}
			werr := rec.WriteCDF(f)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return werr
			}
		}
	}
	return nil
}

// preload writes keys 0..c.preload-1 sequentially in large batches. The batch
// is capped at a quarter of the memtable, since the engine rejects a batch
// larger than MaxMemTableSize (it counts 64 bytes of overhead per op).
func preload(engine storage.Engine, c *config) error {
	values := benchutil.NewValues(c.valueSize, c.seed+99)
	perOp := int64(benchutil.KeySize + c.valueSize + 64)
	batch := c.preloadBatch
	if limit := int(c.memtable / 4 / perOp); batch > limit {
		batch = max(limit, 1)
	}
	ops := make([]storage.Op, 0, batch)
	for i := range c.preload {
		ops = append(ops, storage.Op{Type: storage.OpPut, Key: benchutil.Key(i), Value: values.Next()})
		if len(ops) == batch || i == c.preload-1 {
			if err := engine.WriteBatch(context.Background(), ops); err != nil {
				return err
			}
			ops = make([]storage.Op, 0, batch)
		}
	}
	return nil
}
