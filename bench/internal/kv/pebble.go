package kv

import (
	"bytes"
	"context"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/sstable"
)

// Cache sizes for the two Pebble configurations.
const (
	// TinyCacheBytes is the smallest cache Pebble accepts in practice; it
	// approximates penguin, which has no block cache and reads through the
	// OS page cache.
	TinyCacheBytes = 1 << 20
	// DefaultPebbleCacheBytes is Pebble's own default (8 MiB).
	DefaultPebbleCacheBytes = 8 << 20
)

// Pebble is an embedded Pebble DB configured to resemble penguin.
type Pebble struct {
	name string
	db   *pebble.DB
}

// PebbleOptions returns the options used for the comparison: penguin's
// memtable size, L0 threshold and Bloom bits per key on every level, no
// compression (penguin compresses nothing), and the given block cache.
func PebbleOptions(cfg Config) *pebble.Options {
	opts := &pebble.Options{
		MemTableSize:          uint64(cfg.MemTableSize),
		L0CompactionThreshold: cfg.L0CompactionThreshold,
		Cache:                 pebble.NewCache(cfg.CacheBytes),
	}
	for i := range opts.Levels {
		opts.Levels[i].FilterPolicy = bloom.FilterPolicy(cfg.BloomBitsPerKey)
		opts.Levels[i].Compression = func() *sstable.CompressionProfile { return sstable.NoCompression }
	}
	return opts
}

// OpenPebble opens Pebble in cfg.Dir.
func OpenPebble(name string, cfg Config) (*Pebble, error) {
	opts := PebbleOptions(cfg)
	db, err := pebble.Open(cfg.Dir, opts)
	opts.Cache.Unref()
	if err != nil {
		return nil, err
	}
	return &Pebble{name: name, db: db}, nil
}

// Name implements Store.
func (p *Pebble) Name() string { return p.name }

// Put implements Store.
func (p *Pebble) Put(_ context.Context, key, value []byte) error {
	return p.db.Set(key, value, pebble.Sync)
}

// Batch implements Store.
func (p *Pebble) Batch(_ context.Context, pairs []Pair) error {
	b := p.db.NewBatch()
	for _, kv := range pairs {
		if err := b.Set(kv.Key, kv.Value, nil); err != nil {
			_ = b.Close()
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

// Get implements Store. The value is copied because Pebble's buffer is only
// valid until the closer is closed.
func (p *Pebble) Get(_ context.Context, key []byte) ([]byte, error) {
	v, closer, err := p.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := bytes.Clone(v)
	return out, closer.Close()
}

// ScanPrefix implements Store.
func (p *Pebble) ScanPrefix(ctx context.Context, prefix []byte, limit int, fn func(k, v []byte)) (int, error) {
	return p.ScanFrom(ctx, prefix, prefix, limit, fn)
}

// ScanFrom implements Store with SeekGE, so it does not read keys below start.
func (p *Pebble) ScanFrom(_ context.Context, prefix, start []byte, limit int, fn func(k, v []byte)) (int, error) {
	it, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return 0, err
	}
	n := 0
	if start == nil {
		start = prefix
	}
	for valid := it.SeekGE(start); valid; valid = it.Next() {
		fn(it.Key(), it.Value())
		n++
		if limit > 0 && n >= limit {
			break
		}
	}
	return n, it.Close()
}

// Close implements Store.
func (p *Pebble) Close() error { return p.db.Close() }
