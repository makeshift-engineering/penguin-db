package sstable

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
)

// sstableBenchKeys is the entry count of the benchmark tables: about the
// number of 100 byte entries a 4 MiB memtable holds.
const sstableBenchKeys = 35_000

// writeBenchTable writes keys 0..n-1 with 100 byte values and returns the path.
func writeBenchTable(b *testing.B, dir string, n, expectedKeys int) string {
	b.Helper()
	path := filepath.Join(dir, "bench.sst")
	w, err := NewWriter(path, expectedKeys)
	if err != nil {
		b.Fatal(err)
	}
	values := benchutil.NewValues(benchutil.ValueSize100, benchutil.DefaultSeed)
	for i := range uint64(n) {
		if err := w.Add(benchutil.Key(i), values.Next(), OpcodePut); err != nil {
			b.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		b.Fatal(err)
	}
	return path
}

// BenchmarkWriterBuild measures building one complete SSTable of 35000 entries
// with 100 byte values, including the final fsync. MB/s counts key plus value
// bytes.
func BenchmarkWriterBuild(b *testing.B) {
	dir := b.TempDir()
	b.SetBytes(int64(sstableBenchKeys * (benchutil.KeySize + benchutil.ValueSize100)))
	for b.Loop() {
		writeBenchTable(b, dir, sstableBenchKeys, 10_000)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*sstableBenchKeys), "ns/entry")
}

// BenchmarkReaderGet measures Reader.Get for present keys and for absent keys
// that pass the range check. Gets read from the file with ReadAt (no block
// cache), so the page cache serves them after the first touch.
func BenchmarkReaderGet(b *testing.B) {
	path := writeBenchTable(b, b.TempDir(), sstableBenchKeys, sstableBenchKeys)
	r, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = r.Close() })
	for _, miss := range []bool{false, true} {
		b.Run(fmt.Sprintf("hit=%v", !miss), func(b *testing.B) {
			dist := benchutil.NewUniform(sstableBenchKeys, benchutil.DefaultSeed)
			lookups := make([][]byte, 1<<16)
			for i := range lookups {
				if miss {
					lookups[i] = benchutil.MissKey(dist.Next())
				} else {
					lookups[i] = benchutil.Key(dist.Next())
				}
			}
			i := 0
			for b.Loop() {
				_, found, _, err := r.Get(lookups[i&(1<<16-1)])
				if err != nil || found == miss {
					b.Fatalf("Get: found=%v err=%v", found, err)
				}
				i++
			}
		})
	}
}

// BenchmarkBloomMayContain measures one filter probe at 10 bits per key with
// the filter sized for the keys it holds.
func BenchmarkBloomMayContain(b *testing.B) {
	f := NewBloomFilter(sstableBenchKeys, DefaultBloomBitsPerKey)
	for i := range uint64(sstableBenchKeys) {
		f.Add(benchutil.Key(i))
	}
	for _, miss := range []bool{false, true} {
		b.Run(fmt.Sprintf("present=%v", !miss), func(b *testing.B) {
			dist := benchutil.NewUniform(sstableBenchKeys, benchutil.DefaultSeed)
			lookups := make([][]byte, 1<<16)
			for i := range lookups {
				if miss {
					lookups[i] = benchutil.MissKey(dist.Next())
				} else {
					lookups[i] = benchutil.Key(dist.Next())
				}
			}
			i := 0
			for b.Loop() {
				f.MayContain(lookups[i&(1<<16-1)])
				i++
			}
		})
	}
}
