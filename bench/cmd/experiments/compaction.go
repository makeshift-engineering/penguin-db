package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"sync/atomic"
	"time"

	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

// permStride is an odd number not divisible by 5, so it is coprime with key
// counts such as 10^7, and i*permStride mod n then visits every index once.
const permStride = 7_654_321

// runCompaction loads n distinct keys in a scrambled order with durable
// WriteBatches and samples amplification over time, once per threshold.
//
// write_amp = (WAL + flush + compaction bytes written) / user bytes written.
// space_amp = (.sst + .wal bytes on disk) / user bytes written; every key is
// written once, so user bytes written equals live data.
// read_amp = mean SSTables probed by a sample of Gets of already written keys.
func runCompaction(args []string) error {
	fs := flag.NewFlagSet("compaction", flag.ExitOnError)
	out := fs.String("out", "", "results directory")
	root := fs.String("data-root", "", "parent of the data directories")
	keys := fs.Uint64("keys", 10_000_000, "distinct keys to load")
	valueSize := fs.Int("value-size", benchutil.ValueSize100, "value size in bytes")
	thresholdsFlag := fs.String("thresholds", "2,4,8", "compaction thresholds (L0 files)")
	batch := fs.Int("batch", 1000, "ops per durable WriteBatch")
	interval := fs.Duration("interval", 10*time.Second, "sampling interval")
	readSample := fs.Int("read-sample", 2000, "Gets per sample for read amplification")
	maxLoad := fs.Duration("max-load-time", 30*time.Minute, "stop loading after this long and mark the run capped")
	settle := fs.Duration("max-settle-time", 10*time.Minute, "after loading, wait at most this long for compaction to finish")
	_ = fs.Parse(args)
	thresholds, err := parseInts(*thresholdsFlag)
	if err != nil {
		return err
	}
	if gcd(*keys, permStride) != 1 {
		return errors.New("key count must be coprime with the permutation stride")
	}
	c, err := newCSV(*out, "compaction.csv", []string{
		"threshold", "phase", "elapsed_s", "keys_written", "user_bytes", "wal_bytes", "flush_bytes",
		"compaction_written_bytes", "compaction_read_bytes", "compactions", "write_amp",
		"sst_bytes", "wal_disk_bytes", "space_amp", "l0_files", "l1_files",
		"read_amp_mean", "read_amp_max", "get_p50_us", "get_p99_us", "stall_wakeups", "stall_ms",
	})
	if err != nil {
		return err
	}
	defer c.close()
	for _, t := range thresholds {
		if err := compactionOnce(c, *root, t, *keys, *valueSize, *batch, *interval, *readSample, *maxLoad, *settle); err != nil {
			return fmt.Errorf("threshold %d: %w", t, err)
		}
	}
	return nil
}

func compactionOnce(c *csvFile, root string, threshold int, n uint64, valueSize, batch int,
	interval time.Duration, readSample int, maxLoad, settle time.Duration) error {
	dir, err := freshDir(root, "compaction")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	metrics := &benchutil.CountingMetrics{}
	opts := storage.DefaultOptions()
	opts.CompactionMaxSSTableSize = benchutil.SingleOutputCompactionBytes // finding F1
	opts.CompactionThreshold = threshold
	opts.Metrics = metrics
	opts.WALOptions.SyncObserver = metrics.ObserveWALSync
	engine, err := storage.NewEngine(dir, opts)
	if err != nil {
		return err
	}
	defer engine.Close()

	perm := func(i uint64) uint64 { return i * permStride % n }
	var written atomic.Uint64
	start := time.Now()
	readRNG := benchutil.NewRand(benchutil.DefaultSeed + 17)

	sample := func(phase string) error {
		// Write-side counters, disk usage and levels are read together,
		// before the read sample, so they describe the same moment as wn.
		at := time.Since(start)
		wn := written.Load()
		s := metrics.Snapshot()
		sst, walDisk := dirBytes(dir)
		l0, l1 := manifestLevels(dir)
		userBytes := int64(wn) * int64(benchutil.KeySize+valueSize)
		before := s
		var rec latency.Recorder
		w := rec.NewWorker()
		if wn > 0 {
			for range readSample {
				k := benchutil.Key(perm(readRNG.Uint64N(wn)))
				t0 := latency.Now()
				_, err := engine.Get(k)
				w.Since(t0)
				if err != nil {
					return fmt.Errorf("sample get: %w", err)
				}
			}
		}
		afterReads := metrics.Snapshot()
		reads := afterReads.Sub(&before)
		lat := rec.Summarize()
		spaceAmp := 0.0
		if userBytes > 0 {
			spaceAmp = float64(sst+walDisk) / float64(userBytes)
		}
		return c.row(itoa(threshold), phase, ftoa(at.Seconds(), 1), itoa(wn), itoa(userBytes),
			itoa(s.WALBytes), itoa(s.FlushBytes), itoa(s.CompactionBytesWritten), itoa(s.CompactionBytesRead),
			itoa(s.Compactions), ftoa(s.WriteAmplification(userBytes), 3), itoa(sst), itoa(walDisk), ftoa(spaceAmp, 3),
			itoa(l0), itoa(l1), ftoa(reads.ReadAmplification(), 3), itoa(reads.ProbePercentile(1)),
			us(lat.P50), us(lat.P99), itoa(s.Stalls), itoa(s.StallMs))
	}

	// The writer runs in its own goroutine; samples are taken from this one.
	// Sample Gets run concurrently with writes and compaction, as reads would.
	done := make(chan error, 1)
	stop := make(chan struct{})
	go func() {
		values := benchutil.NewValues(valueSize, benchutil.DefaultSeed)
		ops := make([]storage.Op, 0, batch)
		ctx := context.Background()
		for i := range n {
			ops = append(ops, storage.Op{Type: storage.OpPut, Key: benchutil.Key(perm(i)), Value: values.Next()})
			if len(ops) == batch || i == n-1 {
				if err := engine.WriteBatch(ctx, ops); err != nil {
					done <- err
					return
				}
				written.Store(i + 1)
				ops = make([]storage.Op, 0, batch)
				select {
				case <-stop:
					done <- nil
					return
				default:
				}
			}
		}
		done <- nil
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	capped := time.After(maxLoad)
	phase := "load"
loop:
	for {
		select {
		case err := <-done:
			if err != nil {
				return err
			}
			break loop
		case <-capped:
			close(stop)
			if err := <-done; err != nil {
				return err
			}
			phase = "capped"
			log.Printf("threshold %d: load capped at %v after %d keys", threshold, maxLoad, written.Load())
			break loop
		case <-ticker.C:
			if err := sample("load"); err != nil {
				return err
			}
		}
	}
	if err := sample(phase + "_done"); err != nil {
		return err
	}

	// Wait for background compaction to drain: L0 below the threshold and
	// no new compaction for two consecutive checks.
	settleDeadline := time.Now().Add(settle)
	last := int64(-1)
	quiet := 0
	for time.Now().Before(settleDeadline) {
		time.Sleep(2 * time.Second)
		l0, _ := manifestLevels(dir)
		cnt := metrics.Snapshot().Compactions
		if l0 < threshold && cnt == last {
			quiet++
			if quiet >= 2 {
				break
			}
		} else {
			quiet = 0
		}
		last = cnt
	}
	return sample("settled")
}

func gcd(a, b uint64) uint64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
