package kv

import (
	"bytes"
	"context"
	"errors"
	"io"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	storagepb "github.com/makeshift-engineering/penguin-db/gen/go/storage/v1"
	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

// Penguin is the embedded penguin engine.
type Penguin struct {
	engine storage.Engine
}

// OpenPenguin opens the engine with default options plus cfg overrides.
func OpenPenguin(cfg Config) (*Penguin, error) {
	opts := storage.DefaultOptions()
	opts.CompactionMaxSSTableSize = benchutil.SingleOutputCompactionBytes // finding F1
	if cfg.MemTableSize > 0 {
		opts.MaxMemTableSize = cfg.MemTableSize
	}
	if cfg.L0CompactionThreshold > 0 {
		opts.CompactionThreshold = cfg.L0CompactionThreshold
	}
	opts.BloomBitsPerKey = cfg.BloomBitsPerKey
	if cfg.TunePenguin != nil {
		cfg.TunePenguin(&opts)
	}
	e, err := storage.NewEngine(cfg.Dir, opts)
	if err != nil {
		return nil, err
	}
	return &Penguin{engine: e}, nil
}

// Name implements Store.
func (p *Penguin) Name() string { return "penguin" }

// Put implements Store.
func (p *Penguin) Put(ctx context.Context, key, value []byte) error {
	return p.engine.Put(ctx, key, value)
}

// Batch implements Store.
func (p *Penguin) Batch(ctx context.Context, pairs []Pair) error {
	ops := make([]storage.Op, len(pairs))
	for i, kv := range pairs {
		ops[i] = storage.Op{Type: storage.OpPut, Key: kv.Key, Value: kv.Value}
	}
	return p.engine.WriteBatch(ctx, ops)
}

// Get implements Store.
func (p *Penguin) Get(_ context.Context, key []byte) ([]byte, error) {
	v, err := p.engine.Get(key)
	if errors.Is(err, storage.ErrKeyNotFound) {
		return nil, ErrNotFound
	}
	return v, err
}

// ScanPrefix implements Store.
func (p *Penguin) ScanPrefix(ctx context.Context, prefix []byte, limit int, fn func(k, v []byte)) (int, error) {
	return p.ScanFrom(ctx, prefix, nil, limit, fn)
}

// ScanFrom implements Store. The engine's Scan has no seek: it starts at the
// first key with the prefix, so keys below start are read and skipped. That
// cost is part of what this measures.
func (p *Penguin) ScanFrom(_ context.Context, prefix, start []byte, limit int, fn func(k, v []byte)) (int, error) {
	it, err := p.engine.Scan(prefix)
	if err != nil {
		return 0, err
	}
	defer it.Close()
	n := 0
	for it.Valid() {
		k, v := it.Next()
		if start != nil && bytes.Compare(k, start) < 0 {
			continue
		}
		fn(k, v)
		n++
		if limit > 0 && n >= limit {
			break
		}
	}
	return n, nil
}

// Close implements Store.
func (p *Penguin) Close() error { return p.engine.Close() }

// Remote is penguin's gRPC StorageService.
type Remote struct {
	client storagepb.StorageServiceClient
	close  func() error
}

// NewRemote wraps a gRPC client. closeFn closes the underlying connection.
func NewRemote(client storagepb.StorageServiceClient, closeFn func() error) *Remote {
	return &Remote{client: client, close: closeFn}
}

// Name implements Store.
func (r *Remote) Name() string { return "penguin-grpc" }

// Put implements Store.
func (r *Remote) Put(ctx context.Context, key, value []byte) error {
	_, err := r.client.Put(ctx, &storagepb.PutRequest{Key: key, Value: value})
	return err
}

// Batch implements Store.
func (r *Remote) Batch(ctx context.Context, pairs []Pair) error {
	ops := make([]*storagepb.Op, len(pairs))
	for i, kv := range pairs {
		ops[i] = &storagepb.Op{Type: storagepb.OpType_OP_TYPE_PUT, Key: kv.Key, Value: kv.Value}
	}
	_, err := r.client.WriteBatch(ctx, &storagepb.WriteBatchRequest{Operations: ops})
	return err
}

// Get implements Store.
func (r *Remote) Get(ctx context.Context, key []byte) ([]byte, error) {
	resp, err := r.client.Get(ctx, &storagepb.GetRequest{Key: key})
	if status.Code(err) == codes.NotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return resp.GetValue(), nil
}

// ScanPrefix implements Store.
func (r *Remote) ScanPrefix(ctx context.Context, prefix []byte, limit int, fn func(k, v []byte)) (int, error) {
	return r.ScanFrom(ctx, prefix, nil, limit, fn)
}

// ScanFrom implements Store using the server's cursor: the server starts at
// the prefix and skips every key up to the cursor before streaming.
func (r *Remote) ScanFrom(ctx context.Context, prefix, start []byte, limit int, fn func(k, v []byte)) (int, error) {
	req := &storagepb.ScanRequest{Prefix: prefix, Limit: uint32(limit)}
	if start != nil {
		req.CursorKey = justBefore(start)
	}
	stream, err := r.client.Scan(ctx, req)
	if err != nil {
		return 0, err
	}
	n := 0
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		fn(resp.GetKey(), resp.GetValue())
		n++
	}
}

// justBefore returns a key that sorts before k but after every shorter or
// equal-length key below k, so an exclusive cursor at it includes k.
func justBefore(k []byte) []byte {
	out := bytes.Clone(k)
	if out[len(out)-1] > 0 {
		out[len(out)-1]--
		return append(out, 0xff)
	}
	return out[:len(out)-1]
}

// Close implements Store.
func (r *Remote) Close() error {
	if r.close != nil {
		return r.close()
	}
	return nil
}
