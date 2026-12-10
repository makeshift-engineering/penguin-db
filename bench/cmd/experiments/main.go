// Command experiments runs the Phase 2 design experiments against the
// embedded penguin storage engine and writes CSV and text results.
//
//	experiments walgc      WAL group commit: durable writes/s and fsyncs per write
//	experiments bloom      Bloom filter false-positive rate and miss latency
//	experiments compaction write, read and space amplification over time
//	experiments stalls     write stalls for several MaxImmMemtables values
//	experiments recovery   WAL replay time after the process is killed
//	experiments segids     reproducer: segment ID reuse between compaction and flush
//
// Every engine write is fsynced before it is acknowledged; the engine has no
// other mode. Run "experiments <name> -h" for flags.
package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
)

func main() {
	log.SetFlags(log.Ltime)
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	args := os.Args[2:]
	switch os.Args[1] {
	case "walgc":
		err = runWALGC(args)
	case "bloom":
		err = runBloom(args)
	case "compaction":
		err = runCompaction(args)
	case "stalls":
		err = runStalls(args)
	case "recovery":
		err = runRecovery(args)
	case "segids":
		err = runSegIDs(args)
	case "recovery-child":
		err = runRecoveryChild(args)
	default:
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: experiments walgc|bloom|compaction|stalls|recovery [flags]")
	os.Exit(2)
}

// csvFile writes rows to a CSV file and mirrors them to stdout.
type csvFile struct {
	f *os.File
	w *csv.Writer
}

func newCSV(dir, name string, header []string) (*csvFile, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	c := &csvFile{f: f, w: csv.NewWriter(f)}
	if err := c.row(header...); err != nil {
		_ = f.Close()
		return nil, err
	}
	return c, nil
}

func (c *csvFile) row(fields ...string) error {
	fmt.Println(strings.Join(fields, ","))
	if err := c.w.Write(fields); err != nil {
		return err
	}
	c.w.Flush()
	return c.w.Error()
}

func (c *csvFile) close() error { return c.f.Close() }

func itoa[T ~int | ~int64 | ~uint64](v T) string { return strconv.FormatInt(int64(v), 10) }

func ftoa(v float64, prec int) string { return strconv.FormatFloat(v, 'f', prec, 64) }

func us(d time.Duration) string { return ftoa(float64(d.Nanoseconds())/1e3, 1) }

// splitList splits a comma separated list and drops empty items.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseInts parses a comma separated list of integers.
func parseInts(s string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(s, ",") {
		v, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// parseSizes parses a comma separated list like 64MB,256MB,1GB.
func parseSizes(s string) ([]int64, error) {
	var out []int64
	for _, part := range strings.Split(s, ",") {
		part = strings.ToUpper(strings.TrimSpace(part))
		mult := int64(1)
		switch {
		case strings.HasSuffix(part, "GB"):
			mult, part = 1<<30, strings.TrimSuffix(part, "GB")
		case strings.HasSuffix(part, "MB"):
			mult, part = 1<<20, strings.TrimSuffix(part, "MB")
		}
		v, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, err
		}
		out = append(out, v*mult)
	}
	return out, nil
}

// freshDir creates an empty directory for one run under root.
func freshDir(root, name string) (string, error) {
	if root == "" {
		root = os.TempDir()
	}
	return os.MkdirTemp(root, "penguin-"+name+"-")
}

// dirBytes sums the sizes of .sst and .wal files under dir.
func dirBytes(dir string) (sst, wal int64) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // files can vanish during compaction; skip them
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // same as above
		}
		switch filepath.Ext(path) {
		case ".sst":
			sst += info.Size()
		case ".wal":
			wal += info.Size()
		}
		return nil
	})
	return sst, wal
}

// manifestLevels reads the L0 and L1 file counts from manifest.json.
func manifestLevels(dir string) (l0, l1 int) {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return -1, -1
	}
	var m struct {
		Levels map[string][]string `json:"levels"`
	}
	if json.Unmarshal(data, &m) != nil {
		return -1, -1
	}
	return len(m.Levels["0"]), len(m.Levels["1"])
}

// sstFiles lists .sst files in dir, sorted.
func sstFiles(dir string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.sst"))
	sort.Strings(matches)
	return matches
}

// latencyCols formats a latency report as p50, p99, p99.9 and max in
// microseconds.
func latencyCols(r latency.Report) []string {
	return []string{us(r.Mean), us(r.P50), us(r.P99), us(r.P999), us(r.Max)}
}
