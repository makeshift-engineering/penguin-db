package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

// runStalls writes a fixed amount of data with large durable WriteBatches from
// one goroutine as fast as the engine accepts it, for several MaxImmMemtables
// values, and reports stall counts and time alongside batch latency.
//
// The engine reports stall time truncated to whole milliseconds, once per
// wake-up of a stalled writer. stall_ms is therefore a lower bound; the
// slow_batches and latency columns are measured outside the engine.
func runStalls(args []string) error {
	fs := flag.NewFlagSet("stalls", flag.ExitOnError)
	out := fs.String("out", "", "results directory")
	root := fs.String("data-root", "", "parent of the data directories")
	immFlag := fs.String("max-imm", "1,2,4", "MaxImmMemtables values")
	keys := fs.Uint64("keys", 2_000_000, "keys written per run")
	valueSize := fs.Int("value-size", benchutil.ValueSize100, "value size in bytes")
	batch := fs.Int("batch", 5000, "ops per durable WriteBatch")
	reps := fs.Int("reps", 3, "repetitions")
	slow := fs.Duration("slow", 50*time.Millisecond, "batches slower than this are counted as slow")
	_ = fs.Parse(args)
	imms, err := parseInts(*immFlag)
	if err != nil {
		return err
	}
	c, err := newCSV(*out, "stalls.csv", []string{
		"rep", "max_imm", "keys", "elapsed_s", "user_mb_per_sec", "batches", "stall_wakeups", "stall_ms",
		"slow_batches", "flushes", "compactions", "batch_mean_us", "batch_p50_us", "batch_p99_us", "batch_p999_us", "batch_max_us",
	})
	if err != nil {
		return err
	}
	defer c.close()
	for rep := 1; rep <= *reps; rep++ {
		for _, imm := range imms {
			if err := stallsOnce(c, *root, rep, imm, *keys, *valueSize, *batch, *slow); err != nil {
				return fmt.Errorf("max-imm %d: %w", imm, err)
			}
		}
	}
	return nil
}

func stallsOnce(c *csvFile, root string, rep, imm int, n uint64, valueSize, batch int, slow time.Duration) error {
	dir, err := freshDir(root, "stalls")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	metrics := &benchutil.CountingMetrics{}
	opts := storage.DefaultOptions()
	opts.CompactionMaxSSTableSize = benchutil.SingleOutputCompactionBytes // finding F1
	opts.MaxImmMemtables = imm
	opts.Metrics = metrics
	engine, err := storage.NewEngine(dir, opts)
	if err != nil {
		return err
	}
	defer engine.Close()

	keys := benchutil.NewUniform(benchutil.MaxKeyIndex, benchutil.DefaultSeed)
	values := benchutil.NewValues(valueSize, benchutil.DefaultSeed)
	var rec latency.Recorder
	w := rec.NewWorker()
	slowBatches, batches := 0, 0
	ops := make([]storage.Op, batch)
	ctx := context.Background()
	start := time.Now()
	for written := uint64(0); written < n; written += uint64(batch) {
		for i := range ops {
			ops[i] = storage.Op{Type: storage.OpPut, Key: benchutil.Key(keys.Next()), Value: values.Next()}
		}
		t0 := latency.Now()
		if err := engine.WriteBatch(ctx, ops); err != nil {
			return err
		}
		d := latency.Elapsed(t0)
		w.Record(d)
		batches++
		if d > slow {
			slowBatches++
		}
	}
	elapsed := time.Since(start)
	s := metrics.Snapshot()
	userMB := float64(uint64(batches*batch)*uint64(benchutil.KeySize+valueSize)) / 1e6
	row := make([]string, 0, 16)
	row = append(row, itoa(rep), itoa(imm), itoa(batches*batch), ftoa(elapsed.Seconds(), 2), ftoa(userMB/elapsed.Seconds(), 2),
		itoa(batches), itoa(s.Stalls), itoa(s.StallMs), itoa(slowBatches), itoa(s.Flushes), itoa(s.Compactions))
	row = append(row, latencyCols(rec.Summarize())...)
	return c.row(row...)
}
