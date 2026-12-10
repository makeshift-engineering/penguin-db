//go:build sparseindexexp

// This file is copied into internal/storage/sstable of two git worktrees,
// 1c667f7^ (dense index) and 1c667f7 (sparse index), by
// bench/scripts/sparse-index.sh. It only uses API that exists in both
// commits: NewWriter(path, expectedKeys), Add(key, value, OpcodePut), Close,
// Open, Get and the unexported index slice. The OpcodePut constant is uint8
// in the old commit and opcode.Opcode in the new one; passing the package's
// own constant compiles against both.
package sstable

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

const (
	expKeys      = 35_000 // about one 4 MiB memtable of 100 byte values
	expValueSize = 100
	expTables    = 20 // tables opened at once for the heap measurement
)

func expKey(i int) []byte { return []byte(fmt.Sprintf("user%012d", i)) }

func expValue(rng *rand.Rand) []byte {
	v := make([]byte, expValueSize)
	for i := range v {
		v[i] = byte(rng.Uint32())
	}
	return v
}

func expWriteTable(tb testing.TB, path string) {
	tb.Helper()
	w, err := NewWriter(path, expKeys)
	if err != nil {
		tb.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range expKeys {
		if err := w.Add(expKey(i), expValue(rng), OpcodePut); err != nil {
			tb.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		tb.Fatal(err)
	}
}

// TestSparseIndexReport prints index size on disk and in memory as key=value
// lines for the experiment script to collect.
func TestSparseIndexReport(t *testing.T) {
	dir := t.TempDir()
	paths := make([]string, expTables)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("%06d.sst", i))
		expWriteTable(t, paths[i])
	}

	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	footer := data[len(data)-footerSize:]
	indexOffset := binary.LittleEndian.Uint64(footer[footerIndexOffsetOffset:footerBloomOffsetOffset])
	bloomOffset := binary.LittleEndian.Uint64(footer[footerBloomOffsetOffset:footerBloomNumHashesOffset])

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	readers := make([]*Reader, expTables)
	for i, p := range paths {
		if readers[i], err = Open(p); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)

	r := readers[0]
	var keyBytes int
	for _, e := range r.index {
		keyBytes += len(e.key)
	}
	// Each indexEntry is a 24 byte slice header plus an 8 byte offset, and
	// each key is a separate allocation of len(key) bytes (rounded up to the
	// 16 byte size class for 16 byte keys).
	estimate := len(r.index)*32 + keyBytes

	fmt.Printf("entries_per_table=%d\n", expKeys)
	fmt.Printf("file_bytes=%d\n", len(data))
	fmt.Printf("index_entries=%d\n", len(r.index))
	fmt.Printf("index_block_bytes=%d\n", bloomOffset-indexOffset)
	fmt.Printf("index_in_memory_bytes_estimate=%d\n", estimate)
	fmt.Printf("heap_bytes_per_open_reader=%d\n", (int64(after.HeapAlloc)-int64(before.HeapAlloc))/expTables)
	fmt.Printf("heap_bytes_per_open_reader_note=includes the bloom filter copy (%d bytes) and reader struct\n", bloomOffsetToEnd(len(data), bloomOffset))
	for _, rd := range readers {
		_ = rd.Close()
	}
}

func bloomOffsetToEnd(fileLen int, bloomOffset uint64) int {
	return fileLen - footerSize - int(bloomOffset)
}

// BenchmarkSparseIndexGet measures Reader.Get of present keys, uniformly
// random, from one 35000 entry table. Reads go through ReadAt, served from the
// page cache after the first touch.
func BenchmarkSparseIndexGet(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.sst")
	expWriteTable(b, path)
	r, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	rng := rand.New(rand.NewPCG(3, 4))
	lookups := make([][]byte, 1<<16)
	for i := range lookups {
		lookups[i] = expKey(rng.IntN(expKeys))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, found, _, err := r.Get(lookups[i&(1<<16-1)]); err != nil || !found {
			b.Fatalf("Get: found=%v err=%v", found, err)
		}
	}
}

// BenchmarkSparseIndexOpen measures Open, which loads and parses the index
// and Bloom blocks.
func BenchmarkSparseIndexOpen(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.sst")
	expWriteTable(b, path)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, err := Open(path)
		if err != nil {
			b.Fatal(err)
		}
		_ = r.Close()
	}
}
