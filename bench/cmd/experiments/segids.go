package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

// runSegIDs is a reproducer, not a benchmark. Background compaction reserves
// one segment ID but names every output file it rolls over to with the next
// IDs, which memtable rotation may already have handed to a WAL segment whose
// flush then writes the same NNNNNN.sst path. The run writes a known dataset
// under sustained load, then checks every key while open, after Close, and
// after reopening, for several CompactionMaxSSTableSize values.
func runSegIDs(args []string) error {
	fs := flag.NewFlagSet("segids", flag.ExitOnError)
	out := fs.String("out", "", "results directory")
	root := fs.String("data-root", "", "parent of the data directories")
	sizes := fs.String("max-sstable", "2MB,1048576MB", "CompactionMaxSSTableSize values")
	keys := fs.Int("keys", 200_000, "keys written per run")
	batch := fs.Int("batch", 1000, "ops per durable WriteBatch")
	reps := fs.Int("reps", 3, "repetitions")
	keep := fs.Bool("keep", false, "keep the data directories and print their paths")
	_ = fs.Parse(args)
	maxSizes, err := parseSizes(*sizes)
	if err != nil {
		return err
	}
	c, err := newCSV(*out, "segids.csv", []string{
		"rep", "max_sstable_bytes", "keys", "write_error", "read_errors_open", "missing_open", "wrong_open",
		"close_error", "reopen_error", "read_errors_reopened", "missing_reopened", "wrong_reopened", "shared_l0_l1_names", "first_error",
	})
	if err != nil {
		return err
	}
	defer c.close()
	for rep := 1; rep <= *reps; rep++ {
		for _, size := range maxSizes {
			if err := segIDsOnce(c, *root, rep, uint64(size), *keys, *batch, *keep); err != nil {
				return err
			}
		}
	}
	return nil
}

func segIDsValue(i int) []byte {
	v := make([]byte, benchutil.ValueSize100)
	copy(v, fmt.Sprintf("value-%012d-", i))
	for j := 20; j < len(v); j++ {
		v[j] = byte('a' + (i+j)%26)
	}
	return v
}

// segIDsVerify reads every key and counts read errors, missing keys and wrong values.
func segIDsVerify(engine storage.Engine, n int, firstErr *string) (readErrs, missing, wrong int) {
	for i := 0; i < n; i++ {
		got, err := engine.Get(benchutil.Key(uint64(i)))
		switch {
		case err != nil && !errors.Is(err, storage.ErrKeyNotFound):
			readErrs++
			if *firstErr == "" {
				*firstErr = err.Error()
			}
		case err != nil:
			missing++
		case !bytes.Equal(got, segIDsValue(i)):
			wrong++
		}
	}
	return readErrs, missing, wrong
}

func segIDsOnce(c *csvFile, root string, rep int, maxSST uint64, n, batch int, keep bool) error {
	dir, err := freshDir(root, "segids")
	if err != nil {
		return err
	}
	if keep {
		fmt.Fprintln(os.Stderr, "data:", dir)
	} else {
		defer os.RemoveAll(dir)
	}
	opts := storage.DefaultOptions()
	opts.CompactionMaxSSTableSize = maxSST
	engine, err := storage.NewEngine(dir, opts)
	if err != nil {
		return err
	}
	var firstErr, writeErr, closeErr, reopenErr string
	note := func(s *string, err error) {
		if err != nil {
			*s = "yes"
			if firstErr == "" {
				firstErr = err.Error()
			}
		}
	}
	ctx := context.Background()
	ops := make([]storage.Op, 0, batch)
	// Keys in a fixed permutation so every flush overlaps the L1 key range.
	const stride = 7654321
	if gcd(stride, uint64(n)) != 1 {
		return fmt.Errorf("keys must be coprime with %d", stride)
	}
	for i := 0; i < n && writeErr == ""; i++ {
		k := (i * stride) % n
		ops = append(ops, storage.Op{Type: storage.OpPut, Key: benchutil.Key(uint64(k)), Value: segIDsValue(k)})
		if len(ops) == batch || i == n-1 {
			note(&writeErr, engine.WriteBatch(ctx, ops))
			ops = ops[:0]
		}
	}
	readOpen, missOpen, wrongOpen := segIDsVerify(engine, n, &firstErr)
	note(&closeErr, engine.Close())
	// The manifest after Close: a name in both levels is the collision itself.
	l0, l1 := manifestNames(dir)
	shared := 0
	for name := range l0 {
		if l1[name] {
			shared++
		}
	}

	readReopened, missReopened, wrongReopened := -1, -1, -1
	reopened, err := storage.NewEngine(dir, opts)
	note(&reopenErr, err)
	if err == nil {
		readReopened, missReopened, wrongReopened = segIDsVerify(reopened, n, &firstErr)
		_ = reopened.Close()
	}
	return c.row(itoa(rep), itoa(int(maxSST)), itoa(n), yesNo(writeErr), itoa(readOpen), itoa(missOpen), itoa(wrongOpen),
		yesNo(closeErr), yesNo(reopenErr), itoa(readReopened), itoa(missReopened), itoa(wrongReopened), itoa(shared),
		strings.ReplaceAll(firstErr, ",", ";"))
}

func yesNo(s string) string {
	if s == "" {
		return "no"
	}
	return s
}

// manifestNames returns the L0 and L1 file names recorded in the manifest.
func manifestNames(dir string) (l0, l1 map[string]bool) {
	l0, l1 = map[string]bool{}, map[string]bool{}
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return l0, l1
	}
	var m struct {
		Levels map[string][]string `json:"levels"`
	}
	if json.Unmarshal(data, &m) != nil {
		return l0, l1
	}
	for _, s := range m.Levels["0"] {
		l0[s] = true
	}
	for _, s := range m.Levels["1"] {
		l1[s] = true
	}
	return l0, l1
}
