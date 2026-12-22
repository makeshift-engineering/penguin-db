package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
	"github.com/makeshift-engineering/penguin-db/internal/storage/compactor"
	"github.com/makeshift-engineering/penguin-db/internal/storage/sstable"
)

// runBloom has three parts.
//
//  1. synthetic: filters built exactly as the SSTable writer builds them
//     (sstable.NewBloomFilter(estimatedKeys, bitsPerKey)), filled with
//     loadFactor * estimatedKeys keys, then probed with keys never added.
//     The measured rate is compared with (1 - e^(-kn/m))^k.
//  2. files: SSTables written by the engine at default options (flushes) and
//     by the compactor at default options, probed with absent keys that fall
//     inside each file's key range.
//  3. latency: engine Get of absent keys over an all-L0 dataset with the
//     Bloom check on and off.
func runBloom(args []string) error {
	fs := flag.NewFlagSet("bloom", flag.ExitOnError)
	out := fs.String("out", "", "results directory")
	root := fs.String("data-root", "", "parent of the data directories")
	bitsFlag := fs.String("bits", "5,10,15,20", "bits per key for the synthetic part")
	loadsFlag := fs.String("loads", "0.25,0.5,1,2,3.5,5,10", "actual keys divided by estimated keys")
	estimated := fs.Int("estimated-keys", storage.DefaultOptions().FlushEstimatedKeys, "estimated keys the filter is sized for")
	probes := fs.Int("probes", 1_000_000, "absent-key probes per synthetic filter")
	datasetKeys := fs.Uint64("dataset-keys", 400_000, "keys in the engine dataset for parts 2 and 3")
	gets := fs.Int("gets", 200_000, "Gets per latency configuration")
	_ = fs.Parse(args)

	if err := bloomSynthetic(*out, *bitsFlag, *loadsFlag, *estimated, *probes); err != nil {
		return err
	}
	return bloomEngine(*out, *root, *datasetKeys, *gets)
}

func bloomSynthetic(out, bitsFlag, loadsFlag string, estimated, probes int) error {
	bitsList, err := parseInts(bitsFlag)
	if err != nil {
		return err
	}
	var loads []float64
	for _, s := range splitList(loadsFlag) {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		loads = append(loads, v)
	}
	c, err := newCSV(out, "bloom-fpr-synthetic.csv", []string{
		"bits_per_key", "k", "estimated_keys", "actual_keys", "load_factor", "m_bits",
		"effective_bits_per_key", "probes", "false_positives", "measured_fpr", "theory_fpr",
	})
	if err != nil {
		return err
	}
	defer c.close()
	for _, bits := range bitsList {
		for _, load := range loads {
			n := int(math.Round(load * float64(estimated)))
			f := sstable.NewBloomFilter(estimated, bits)
			for i := range uint64(n) {
				f.Add(benchutil.Key(i))
			}
			fp := 0
			for i := range uint64(probes) {
				// Probe keys come from a range that was never added.
				if f.MayContain(benchutil.Key(uint64(n) + 1_000_000_000 + i)) {
					fp++
				}
			}
			m := float64(len(f.Bytes()) * 8)
			k := float64(f.NumHashes())
			theory := math.Pow(1-math.Exp(-k*float64(n)/m), k)
			if err := c.row(itoa(bits), ftoa(k, 0), itoa(estimated), itoa(n), ftoa(load, 2), ftoa(m, 0),
				ftoa(m/float64(n), 2), itoa(probes), itoa(fp), ftoa(float64(fp)/float64(probes), 6), ftoa(theory, 6)); err != nil {
				return err
			}
		}
	}
	return nil
}

// bloomBytes reads the Bloom block size from an SSTable footer.
func bloomBytes(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	const footerSize = 25
	footer := data[len(data)-footerSize:]
	return int64(len(data)) - footerSize - int64(binary.LittleEndian.Uint64(footer[8:16])), nil
}

func bloomEngine(out, root string, n uint64, gets int) error {
	dir, err := freshDir(root, "bloom")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	opts := storage.DefaultOptions()
	opts.CompactionThreshold = 1 << 30
	if err := loadDataset(dir, &opts, n, benchutil.ValueSize100); err != nil {
		return err
	}
	l0 := sstFiles(dir)

	compactDir := filepath.Join(dir, "compacted")
	if err := os.MkdirAll(compactDir, 0o755); err != nil {
		return err
	}
	ids := make([]int, len(l0))
	for i := range ids {
		ids[i] = i + 1
	}
	def := storage.DefaultOptions()
	res, err := compactor.Run(&compactor.Task{
		InputFiles: l0, FileIDs: ids, OutputDirectory: compactDir, NextSegmentID: 1000, IsBottomLevel: true,
	}, compactor.WithEstimatedKeys(def.CompactionEstimatedKeys), compactor.WithMaxSSTableSize(def.CompactionMaxSSTableSize),
		compactor.WithReadBufferSize(def.CompactionReadBufferSize))
	if err != nil {
		return err
	}

	c, err := newCSV(out, "bloom-fpr-files.csv", []string{
		"kind", "file", "entries", "estimated_keys", "load_factor", "bloom_bytes", "effective_bits_per_key",
		"probes", "false_positives", "measured_fpr", "theory_fpr",
	})
	if err != nil {
		return err
	}
	defer c.close()
	for _, set := range []struct {
		kind      string
		files     []string
		estimated int
	}{
		{"flush", l0, def.FlushEstimatedKeys},
		{"compaction", res.NewFilesCreated, def.CompactionEstimatedKeys},
	} {
		for _, path := range set.files {
			if err := probeFile(c, set.kind, path, set.estimated); err != nil {
				return err
			}
		}
	}

	return bloomLatency(out, dir, &opts, n, gets)
}

// probeFile probes absent keys inside the file's key range: MissKey(i) sorts
// between Key(i) and Key(i+1), so it passes any range check.
func probeFile(c *csvFile, kind, path string, estimated int) error {
	r, err := sstable.Open(path)
	if err != nil {
		return err
	}
	defer r.Close()
	minIdx, err := keyIndex(r.MinKey())
	if err != nil {
		return err
	}
	maxIdx, err := keyIndex(r.MaxKey())
	if err != nil {
		return err
	}
	entries := int(r.EntryCount())
	probes, fp := 0, 0
	for i := minIdx; i < maxIdx; i++ {
		probes++
		if r.BloomMayContain(benchutil.MissKey(i)) {
			fp++
		}
	}
	bb, err := bloomBytes(path)
	if err != nil {
		return err
	}
	m := float64(bb * 8)
	k := math.Floor(10 * math.Ln2)
	theory := math.Pow(1-math.Exp(-k*float64(entries)/m), k)
	return c.row(kind, filepath.Base(path), itoa(entries), itoa(estimated), ftoa(float64(entries)/float64(estimated), 2),
		itoa(bb), ftoa(m/float64(entries), 2), itoa(probes), itoa(fp), ftoa(float64(fp)/float64(max(probes, 1)), 6), ftoa(theory, 6))
}

func keyIndex(key []byte) (uint64, error) {
	s := strings.TrimPrefix(string(key), "user")
	return strconv.ParseUint(s, 10, 64)
}

// loadDataset writes keys 0..n-1 sequentially and closes the engine, which
// flushes the memtable, so every key ends up in an L0 file.
func loadDataset(dir string, opts *storage.Options, n uint64, valueSize int) error {
	engine, err := storage.NewEngine(dir, *opts)
	if err != nil {
		return err
	}
	values := benchutil.NewValues(valueSize, benchutil.DefaultSeed)
	batch := int(opts.MaxMemTableSize / 4 / int64(benchutil.KeySize+valueSize+64))
	ops := make([]storage.Op, 0, batch)
	for i := range n {
		ops = append(ops, storage.Op{Type: storage.OpPut, Key: benchutil.Key(i), Value: values.Next()})
		if len(ops) == batch || i == n-1 {
			if err := engine.WriteBatch(context.Background(), ops); err != nil {
				_ = engine.Close()
				return err
			}
			ops = make([]storage.Op, 0, batch)
		}
	}
	return engine.Close()
}

func bloomLatency(out, dir string, opts *storage.Options, n uint64, gets int) error {
	c, err := newCSV(out, "bloom-miss-latency.csv", []string{
		"bloom", "l0_files", "gets", "files_probed_per_get", "mean_us", "p50_us", "p99_us", "p999_us", "max_us",
	})
	if err != nil {
		return err
	}
	defer c.close()
	keys := benchutil.NewUniform(n, benchutil.DefaultSeed+5)
	lookups := make([][]byte, gets)
	for i := range lookups {
		lookups[i] = benchutil.MissKey(keys.Next())
	}
	l0, _ := manifestLevels(dir)
	for _, bloom := range []bool{true, false} {
		metrics := &benchutil.CountingMetrics{}
		o := *opts
		o.DisableBloomFilter = !bloom
		o.Metrics = metrics
		engine, err := storage.NewEngine(dir, o)
		if err != nil {
			return err
		}
		// One untimed pass warms the page cache so both settings read warm files.
		for _, k := range lookups[:min(len(lookups), 20_000)] {
			_, _ = engine.Get(k)
		}
		before := metrics.Snapshot()
		var rec latency.Recorder
		w := rec.NewWorker()
		for _, k := range lookups {
			t0 := latency.Now()
			_, err := engine.Get(k)
			w.Since(t0)
			if !errors.Is(err, storage.ErrKeyNotFound) {
				_ = engine.Close()
				return fmt.Errorf("expected miss, got %w", err)
			}
		}
		after := metrics.Snapshot()
		d := after.Sub(&before)
		if err := engine.Close(); err != nil {
			return err
		}
		if err := c.row(append([]string{fmt.Sprint(bloom), itoa(l0), itoa(gets), ftoa(float64(d.FilesProbed)/float64(gets), 3)},
			latencyCols(rec.Summarize())...)...); err != nil {
			return err
		}
	}
	return nil
}
