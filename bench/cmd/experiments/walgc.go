package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
	"github.com/makeshift-engineering/penguin-db/internal/storage/wal"
)

// runWALGC measures durable write throughput and WAL fsyncs per acknowledged
// write at several writer counts, with group commit on (default WAL options)
// and off (BatchSizeBytes=1, one ticket per fsync).
//
// Two layers are measured. layer=engine calls storage.Engine.Put. layer=wal
// calls wal.LogWriter.Append directly on a standalone WAL, which shows what
// the group commit worker can do when callers are not serialized above it.
func runWALGC(args []string) error {
	fs := flag.NewFlagSet("walgc", flag.ExitOnError)
	out := fs.String("out", "", "results directory")
	root := fs.String("data-root", "", "parent of the per-run data directories (default: temp dir)")
	writersFlag := fs.String("writers", "1,4,16,64,256", "writer goroutine counts")
	duration := fs.Duration("duration", 5*time.Second, "measured time per configuration")
	reps := fs.Int("reps", 3, "repetitions of the whole matrix")
	valueSize := fs.Int("value-size", benchutil.ValueSize100, "value size in bytes")
	layers := fs.String("layers", "engine,wal", "layers to measure")
	_ = fs.Parse(args)
	writerCounts, err := parseInts(*writersFlag)
	if err != nil {
		return err
	}
	c, err := newCSV(*out, "walgc.csv", []string{
		"rep", "layer", "writers", "group_commit", "duration_s", "writes", "writes_per_sec",
		"batch_fsyncs", "fsyncs_per_write", "mean_us", "p50_us", "p99_us", "p999_us", "max_us",
	})
	if err != nil {
		return err
	}
	defer c.close()

	for rep := 1; rep <= *reps; rep++ {
		for _, layer := range splitList(*layers) {
			for _, w := range writerCounts {
				for _, gc := range []bool{true, false} {
					res, err := walgcOnce(layer, *root, w, gc, *duration, *valueSize)
					if err != nil {
						return fmt.Errorf("%s writers=%d gc=%v: %w", layer, w, gc, err)
					}
					row := make([]string, 0, 14)
					row = append(row,
						itoa(rep), layer, itoa(w), fmt.Sprint(gc), ftoa(res.elapsed.Seconds(), 3),
						itoa(res.writes), ftoa(float64(res.writes)/res.elapsed.Seconds(), 1),
						itoa(res.fsyncs), ftoa(float64(res.fsyncs)/float64(res.writes), 4),
					)
					row = append(row, latencyCols(res.lat)...)
					if err := c.row(row...); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

type walgcResult struct {
	elapsed time.Duration
	writes  int64
	fsyncs  int64
	lat     latency.Report
}

func walgcOnce(layer, root string, writers int, groupCommit bool, d time.Duration, valueSize int) (walgcResult, error) {
	dir, err := freshDir(root, "walgc")
	if err != nil {
		return walgcResult{}, err
	}
	defer os.RemoveAll(dir)

	var fsyncs atomic.Int64
	observer := func(tickets, _ int) {
		if tickets > 0 {
			fsyncs.Add(1)
		}
	}
	walOpts := wal.DefaultOptions()
	walOpts.SyncObserver = observer
	if !groupCommit {
		walOpts.BatchSizeBytes = 1
	}

	var write func(key, value []byte) error
	var closeFn func() error
	switch layer {
	case "engine":
		opts := storage.DefaultOptions()
		opts.CompactionMaxSSTableSize = benchutil.SingleOutputCompactionBytes // finding F1
		opts.WALOptions = walOpts
		engine, err := storage.NewEngine(dir, opts)
		if err != nil {
			return walgcResult{}, err
		}
		ctx := context.Background()
		write = func(k, v []byte) error { return engine.Put(ctx, k, v) }
		closeFn = engine.Close
	case "wal":
		w, err := wal.NewLogWriter(dir, 1,
			wal.WithBatchSizeBytes(walOpts.BatchSizeBytes), wal.WithSyncObserver(observer))
		if err != nil {
			return walgcResult{}, err
		}
		write = func(k, v []byte) error {
			return w.Append(&wal.Record{Opcode: wal.OpcodePut, Key: k, Value: v})
		}
		closeFn = w.Close
	default:
		return walgcResult{}, fmt.Errorf("unknown layer %q", layer)
	}

	var rec latency.Recorder
	var writes atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	start := time.Now()
	deadline := start.Add(d)
	for i := range writers {
		wg.Add(1)
		lw := rec.NewWorker()
		go func(id int) {
			defer wg.Done()
			seed := benchutil.DefaultSeed + uint64(id)*101
			keys := benchutil.NewUniform(benchutil.MaxKeyIndex, seed)
			values := benchutil.NewValues(valueSize, seed)
			for time.Now().Before(deadline) {
				k, v := benchutil.Key(keys.Next()), values.Next()
				t0 := latency.Now()
				err := write(k, v)
				lw.Since(t0)
				if err != nil {
					errCh <- err
					return
				}
				writes.Add(1)
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	fsyncCount := fsyncs.Load()
	close(errCh)
	if err := <-errCh; err != nil {
		return walgcResult{}, err
	}
	if err := closeFn(); err != nil {
		log.Printf("close: %v", err)
	}
	return walgcResult{elapsed: elapsed, writes: writes.Load(), fsyncs: fsyncCount, lat: rec.Summarize()}, nil
}
