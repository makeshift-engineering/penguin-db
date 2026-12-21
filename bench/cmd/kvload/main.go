// Command kvload drives penguin's storage API, or Pebble, with a configurable
// Get/Put mix and reports throughput and latency percentiles. With -target
// grpc it starts a real penguin-storage process and talks to it over gRPC on
// loopback; with -target embedded it calls the engine in-process, so the
// difference between the two is the cost of the gRPC layer and process
// boundary. The pebble targets run Pebble embedded behind the same interface.
//
// For -target embedded, the engine flags (-memtable, -bloom-bits, -no-bloom,
// -group-commit, ...) change penguin's options and -counters prints the
// engine's own counters for the measured phase: fsyncs, flushes, compactions,
// stalls and SSTables probed per Get.
//
// Every write is fsynced before it is acknowledged, on every target.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/makeshift-engineering/penguin-db/bench/internal/kv"
	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/bench/internal/proc"
	storagepb "github.com/makeshift-engineering/penguin-db/gen/go/storage/v1"
	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

// Flags that only the embedded stores accept, and the subset only penguin
// embedded accepts. The gRPC target takes its settings from the
// penguin-storage process.
var (
	embeddedFlags = []string{"memtable", "compaction-threshold", "bloom-bits"}
	penguinFlags  = []string{"max-sstable", "max-imm", "no-bloom", "group-commit", "counters"}
)

func main() {
	log.SetFlags(log.Ltime)
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	defaults := storage.DefaultOptions()
	target := flag.String("target", "grpc", "grpc (penguin-storage over loopback gRPC), embedded (penguin in process), pebble-tinycache or pebble-defaultcache")
	storageBin := flag.String("storage-bin", "bin/penguin-storage", "penguin-storage binary for -target grpc")
	root := flag.String("data-root", "", "parent of the data directory")
	out := flag.String("out", "", "append a CSV row to out/kvload.csv")
	label := flag.String("label", "", "label column for the CSV row")
	concurrency := flag.Int("concurrency", 16, "client goroutines")
	duration := flag.Duration("duration", 10*time.Second, "measured duration")
	dist := flag.String("dist", "uniform", "key distribution: sequential, uniform, zipfian, scrambled-zipfian")
	readRatio := flag.Float64("read-ratio", 0.5, "fraction of operations that are Gets")
	valueSize := flag.Int("value-size", 100, "value size in bytes")
	keys := flag.Uint64("keys", 200_000, "key space; keys 0..keys-1 are preloaded")
	batch := flag.Int("batch", 1, "keys per write; above 1 each write is one atomic batch")

	memtable := flag.Int64("memtable", defaults.MaxMemTableSize, "memtable size in bytes (embedded and pebble)")
	threshold := flag.Int("compaction-threshold", defaults.CompactionThreshold, "L0 files that trigger compaction (embedded and pebble)")
	bloomBits := flag.Int("bloom-bits", 10, "Bloom bits per key (embedded and pebble)")
	maxSSTable := flag.Uint64("max-sstable", benchutil.SingleOutputCompactionBytes, "CompactionMaxSSTableSize in bytes (embedded; the default avoids finding F1, the engine default is 2 MiB)")
	maxImm := flag.Int("max-imm", defaults.MaxImmMemtables, "MaxImmMemtables (embedded)")
	noBloom := flag.Bool("no-bloom", false, "skip Bloom filter checks on Get (embedded)")
	groupCommit := flag.Bool("group-commit", true, "false sets WAL BatchSizeBytes to 1, one fsync per write (embedded)")
	counters := flag.Bool("counters", false, "count engine events and print them after the run (embedded)")
	flag.Parse()

	if *concurrency < 1 || *batch < 1 || *keys == 0 {
		return errors.New("concurrency, batch and keys must be positive")
	}
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, name := range append(embeddedFlags, penguinFlags...) {
		if set[name] && *target == "grpc" {
			return fmt.Errorf("-%s does not apply to -target grpc", name)
		}
	}
	for _, name := range penguinFlags {
		if set[name] && *target != "embedded" {
			return fmt.Errorf("-%s applies only to -target embedded", name)
		}
	}

	if *root == "" {
		*root = os.TempDir()
	}
	dir, err := os.MkdirTemp(*root, "penguin-kvload-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	cfg := kv.DefaultConfig(dir)
	cfg.MemTableSize = *memtable
	cfg.L0CompactionThreshold = *threshold
	cfg.BloomBitsPerKey = *bloomBits
	var metrics *benchutil.CountingMetrics
	if *counters {
		metrics = &benchutil.CountingMetrics{}
	}
	cfg.TunePenguin = func(o *storage.Options) {
		o.CompactionMaxSSTableSize = *maxSSTable
		o.MaxImmMemtables = *maxImm
		o.DisableBloomFilter = *noBloom
		if !*groupCommit {
			o.WALOptions.BatchSizeBytes = 1
		}
		if metrics != nil {
			o.Metrics = metrics
			o.WALOptions.SyncObserver = metrics.ObserveWALSync
		}
	}

	var store kv.Store
	switch *target {
	case "embedded":
		store, err = kv.OpenPenguin(cfg)
	case "pebble-tinycache", "pebble-defaultcache":
		store, err = kv.Open(*target, cfg)
	case "grpc":
		var p *proc.Process
		p, err = proc.StartStorage(*storageBin, filepath.Join(dir, "data"), filepath.Join(dir, "storage.log"))
		if err == nil {
			defer p.Kill()
			var conn *grpc.ClientConn
			conn, err = grpc.NewClient(p.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err == nil {
				store = kv.NewRemote(storagepb.NewStorageServiceClient(conn), conn.Close)
			}
		}
	default:
		err = fmt.Errorf("unknown target %q", *target)
	}
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = store.Close()
		}
	}()

	// Preload in batches of up to 1,000 keys, capped at a quarter of the
	// memtable, since penguin rejects a batch larger than MaxMemTableSize (it
	// counts 64 bytes of overhead per key).
	ctx := context.Background()
	preloadBatch := 1000
	if limit := int(*memtable / 4 / int64(benchutil.KeySize+*valueSize+64)); preloadBatch > limit {
		preloadBatch = max(limit, 1)
	}
	values := benchutil.NewValues(*valueSize, benchutil.DefaultSeed)
	pairs := make([]kv.Pair, 0, preloadBatch)
	for i := range *keys {
		pairs = append(pairs, kv.Pair{Key: benchutil.Key(i), Value: values.Next()})
		if len(pairs) == cap(pairs) || i == *keys-1 {
			if err := store.Batch(ctx, pairs); err != nil {
				return fmt.Errorf("preload: %w", err)
			}
			pairs = make([]kv.Pair, 0, preloadBatch)
		}
	}

	var before benchutil.Snapshot
	if metrics != nil {
		before = metrics.Snapshot()
	}
	var readLat, writeLat latency.Recorder
	var reads, writes, misses atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, *concurrency)
	start := time.Now()
	deadline := start.Add(*duration)
	for w := range *concurrency {
		wg.Add(1)
		rw, ww := readLat.NewWorker(), writeLat.NewWorker()
		go func(id int) {
			defer wg.Done()
			seed := benchutil.DefaultSeed + uint64(id)*977
			d, err := benchutil.NewDistribution(*dist, *keys, seed)
			if err != nil {
				errCh <- err
				return
			}
			vals := benchutil.NewValues(*valueSize, seed)
			mix := benchutil.NewRand(seed + 3)
			for time.Now().Before(deadline) {
				k := benchutil.Key(d.Next())
				if mix.Float64() < *readRatio {
					t0 := latency.Now()
					_, err := store.Get(ctx, k)
					rw.Since(t0)
					switch {
					case errors.Is(err, kv.ErrNotFound):
						misses.Add(1)
					case err != nil:
						errCh <- err
						return
					}
					reads.Add(1)
					continue
				}
				var err error
				if *batch == 1 {
					v := vals.Next()
					t0 := latency.Now()
					err = store.Put(ctx, k, v)
					ww.Since(t0)
				} else {
					b := make([]kv.Pair, *batch)
					b[0] = kv.Pair{Key: k, Value: vals.Next()}
					for i := 1; i < *batch; i++ {
						b[i] = kv.Pair{Key: benchutil.Key(d.Next()), Value: vals.Next()}
					}
					t0 := latency.Now()
					err = store.Batch(ctx, b)
					ww.Since(t0)
				}
				if err != nil {
					errCh <- err
					return
				}
				writes.Add(int64(*batch))
			}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	close(errCh)
	if err := <-errCh; err != nil {
		return err
	}
	var measured benchutil.Snapshot
	if metrics != nil {
		after := metrics.Snapshot()
		measured = after.Sub(&before)
	}
	closeStart := time.Now()
	closed = true
	if err := store.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	closeTime := time.Since(closeStart)

	total := reads.Load() + writes.Load()
	rr, wr := readLat.Summarize(), writeLat.Summarize()
	fmt.Printf("target=%s concurrency=%d dist=%s read_ratio=%.2f value_size=%d keys=%d batch=%d\n", *target, *concurrency, *dist, *readRatio, *valueSize, *keys, *batch)
	fmt.Printf("durability=every write fsynced before acknowledgement\n")
	fmt.Printf("elapsed=%v ops=%d ops_per_sec=%.1f reads=%d read_misses=%d writes=%d\n", elapsed.Round(time.Millisecond), total, float64(total)/elapsed.Seconds(), reads.Load(), misses.Load(), writes.Load())
	fmt.Printf("read_latency (per Get): %s\nwrite_latency (per write call): %s\n", rr, wr)
	fmt.Printf("close_time=%v (final flush, not included above)\n", closeTime.Round(time.Millisecond))
	if metrics != nil {
		userBytes := writes.Load() * int64(benchutil.KeySize+*valueSize)
		fmt.Printf("engine: memtable=%d compaction_threshold=%d bloom_bits=%d no_bloom=%v max_sstable=%d max_imm=%d group_commit=%v\n",
			*memtable, *threshold, *bloomBits, *noBloom, *maxSSTable, *maxImm, *groupCommit)
		fmt.Printf("-- engine counters for the measured phase --\n%s", measured.Summary(userBytes))
	}

	if *out != "" {
		if err := os.MkdirAll(*out, 0o755); err != nil {
			return err
		}
		path := filepath.Join(*out, "kvload.csv")
		_, statErr := os.Stat(path)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		if statErr != nil {
			fmt.Fprintln(f, "label,target,concurrency,dist,read_ratio,value_size,keys,duration_s,ops_per_sec,reads,writes,"+
				"read_mean_us,read_p50_us,read_p95_us,read_p99_us,read_p999_us,read_max_us,"+
				"write_mean_us,write_p50_us,write_p95_us,write_p99_us,write_p999_us,write_max_us,batch")
		}
		cols := []string{*label, *target, fmt.Sprint(*concurrency), *dist, fmt.Sprintf("%.2f", *readRatio), fmt.Sprint(*valueSize),
			fmt.Sprint(*keys), fmt.Sprintf("%.3f", elapsed.Seconds()), fmt.Sprintf("%.1f", float64(total)/elapsed.Seconds()),
			fmt.Sprint(reads.Load()), fmt.Sprint(writes.Load())}
		for _, r := range []latency.Report{rr, wr} {
			for _, d := range []time.Duration{r.Mean, r.P50, r.P95, r.P99, r.P999, r.Max} {
				cols = append(cols, fmt.Sprintf("%.1f", float64(d.Nanoseconds())/1e3))
			}
		}
		cols = append(cols, fmt.Sprint(*batch))
		fmt.Fprintln(f, strings.Join(cols, ","))
	}
	return nil
}
