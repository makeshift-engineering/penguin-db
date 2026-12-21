// Package kv puts the embedded penguin engine, the penguin gRPC service and
// Pebble behind one small interface so the same workloads can drive each.
//
// Durability: every Put and Batch on every implementation is synced before it
// returns. Penguin always fsyncs its WAL; Pebble is called with pebble.Sync.
package kv

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

// ErrNotFound is returned by Get for an absent key.
var ErrNotFound = errors.New("kv: not found")

// Pair is one key-value entry of a batch.
type Pair struct {
	Key, Value []byte
}

// Store is the common interface. Implementations must be safe for concurrent
// use. Keys and values passed in must not be modified afterwards, because the
// penguin engine keeps the caller's slices.
type Store interface {
	// Name identifies the implementation and its configuration in results.
	Name() string
	// Put durably writes one key.
	Put(ctx context.Context, key, value []byte) error
	// Batch durably and atomically writes several keys.
	Batch(ctx context.Context, pairs []Pair) error
	// Get returns the value or ErrNotFound.
	Get(ctx context.Context, key []byte) ([]byte, error)
	// ScanPrefix visits up to limit keys (0 means all) that start with prefix,
	// in order, and returns the number visited.
	ScanPrefix(ctx context.Context, prefix []byte, limit int, fn func(k, v []byte)) (int, error)
	// ScanFrom visits up to limit keys that start with prefix and are >= start.
	ScanFrom(ctx context.Context, prefix, start []byte, limit int, fn func(k, v []byte)) (int, error)
	// Close releases the store.
	Close() error
}

// Config holds the settings shared by the embedded stores.
type Config struct {
	// Dir is the data directory.
	Dir string
	// MemTableSize in bytes; 4 MiB matches penguin's default.
	MemTableSize int64
	// L0CompactionThreshold in files; 4 matches penguin's default.
	L0CompactionThreshold int
	// BloomBitsPerKey; 10 matches penguin's default.
	BloomBitsPerKey int
	// CacheBytes is Pebble's block cache size. Penguin has no block cache.
	CacheBytes int64
	// TunePenguin, if set, adjusts penguin's options after the settings
	// above are applied. Pebble ignores it.
	TunePenguin func(*storage.Options)
}

// DefaultConfig mirrors penguin's defaults.
func DefaultConfig(dir string) Config {
	return Config{Dir: dir, MemTableSize: 4 << 20, L0CompactionThreshold: 4, BloomBitsPerKey: 10}
}

// Open builds a store by name: penguin, pebble-tinycache or pebble-defaultcache.
func Open(name string, cfg Config) (Store, error) {
	switch name {
	case "penguin":
		return OpenPenguin(cfg)
	case "pebble-tinycache":
		cfg.CacheBytes = TinyCacheBytes
		return OpenPebble(name, cfg)
	case "pebble-defaultcache":
		cfg.CacheBytes = DefaultPebbleCacheBytes
		return OpenPebble(name, cfg)
	default:
		return nil, fmt.Errorf("kv: unknown store %q", name)
	}
}

// prefixEnd returns the smallest key greater than every key with prefix, or
// nil when there is none.
func prefixEnd(prefix []byte) []byte {
	end := bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		end[i]++
		if end[i] != 0 {
			return end[:i+1]
		}
	}
	return nil
}
