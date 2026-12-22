package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/makeshift-engineering/penguin-db/internal/storage/memtable"
	"github.com/makeshift-engineering/penguin-db/internal/storage/opcode"
	"github.com/makeshift-engineering/penguin-db/internal/storage/sstable"
	"github.com/makeshift-engineering/penguin-db/internal/storage/utils"
	"github.com/makeshift-engineering/penguin-db/internal/storage/wal"
)

// Level constants for explicit layout semantics.
const (
	// levelZero (L0) contains SSTables flushed directly from memtables; key ranges may overlap.
	levelZero = 0
	// levelOne (L1) contains SSTables resulting from compaction; key ranges are strictly non-overlapping.
	levelOne  = 1
	numLevels = 2
)

// Sentinel errors for the storage package.
var (
	ErrKeyNotFound    = errors.New("key not found")
	ErrEmptyKey       = errors.New("empty key")
	ErrEngineClosed   = errors.New("engine is closing")
	ErrActiveWALNil   = errors.New("active WAL is nil")
	ErrSnapshotClosed = errors.New("snapshot is closed")
)

// OpType represents the operation type in a WriteBatch.
type OpType uint8

const (
	// OpPut represents an insert or update operation.
	OpPut OpType = 0x01
	// OpDelete represents a logical deletion tombstone operation.
	OpDelete OpType = 0x02
)

// IsDeleted reports whether the OpType represents a tombstone deletion.
func (op OpType) IsDeleted() bool { return op == OpDelete }

// Opcode returns the raw on-disk opcode for this operation type.
// The result is safe to pass directly to wal.Record.Opcode and sstable.Writer.Add.
func (op OpType) Opcode() opcode.Opcode {
	if op == OpDelete {
		return opcode.OpDelete
	}
	return opcode.OpPut
}

// OpTypeFromIsDeleted maps a boolean tombstone flag to the matching OpType.
func OpTypeFromIsDeleted(deleted bool) OpType {
	if deleted {
		return OpDelete
	}
	return OpPut
}

// Op represents a single Put or Delete operation within a WriteBatch.
type Op struct {
	// Type specifies whether the operation is a Put or Delete.
	Type OpType
	// Key is the record key to be written.
	Key []byte
	// Value is the payload to be written (nil for OpDelete).
	Value []byte
}

// Engine defines the top-level interface for the storage engine.
type Engine interface {
	// Put writes a single key-value pair to the database.
	Put(ctx context.Context, key, value []byte) error

	// Get retrieves a value for a given key. Returns ErrKeyNotFound if absent or logically deleted.
	Get(key []byte) ([]byte, error)

	// Delete writes a tombstone for a key, marking it as logically deleted.
	Delete(ctx context.Context, key []byte) error

	// Scan returns a prefix-filtered sorted iterator starting at the first key >= prefix.
	// Returns an error if the engine is closing or has a background error.
	Scan(prefix []byte) (Iterator, error)

	// WriteBatch writes multiple operations atomically to the database.
	WriteBatch(ctx context.Context, operations []Op) error

	// Snapshot returns a point-in-time Snapshot of the database.
	Snapshot() (Snapshot, error)

	// Close flushes memory tables and closes all open files and background workers.
	Close() error
}

// Options configures runtime parameters for the storage engine.
type Options struct {
	// MaxMemTableSize is the maximum size in bytes of the active MemTable before freezing and flushing.
	MaxMemTableSize int64
	// MemTableMaxLevel is the maximum level height configuration for SkipLists.
	MemTableMaxLevel int
	// CompactionThreshold is the number of L0 files allowed before triggering compaction.
	CompactionThreshold int
	// WALOptions provides functional options for the WAL LogWriter.
	WALOptions wal.Options
	// Metrics is an optional hook for tracking engine performance.
	Metrics Metrics
	// MaxImmMemtables is the maximum allowed immutable memtables in the queue before write stall triggers.
	MaxImmMemtables int
	// FlushEstimatedKeys is the expected key count pre-allocated for bloom filters and indexes during flush.
	FlushEstimatedKeys int
	// CompactionReadBufferSize is the read buffer size used when merging files during compaction.
	CompactionReadBufferSize int
	// CompactionEstimatedKeys is the expected key count pre-allocated for bloom filters and indexes during compaction.
	CompactionEstimatedKeys int
	// CompactionMaxSSTableSize is the size threshold after which compacted SSTables roll over to a new file.
	CompactionMaxSSTableSize uint64
	// AllowZeroMaxImmMemtables is a test-only flag to allow MaxImmMemtables to be 0.
	AllowZeroMaxImmMemtables bool
	// BloomBitsPerKey is a test and benchmark knob that sets the Bloom filter
	// bits per key of flushed and compacted SSTables. Zero keeps the sstable
	// package default (sstable.DefaultBloomBitsPerKey).
	BloomBitsPerKey int
	// DisableBloomFilter is a test and benchmark knob. When true, point reads
	// skip the Bloom filter check and search every candidate SSTable. Filters
	// are still written, so files stay compatible.
	DisableBloomFilter bool
}

// DefaultOptions returns the standard parameters.
func DefaultOptions() Options {
	return Options{
		MaxMemTableSize:          4 * 1024 * 1024,
		MemTableMaxLevel:         12,
		CompactionThreshold:      4,
		WALOptions:               wal.DefaultOptions(),
		Metrics:                  nopMetrics{},
		MaxImmMemtables:          2,
		FlushEstimatedKeys:       10000,
		CompactionReadBufferSize: 1024 * 1024,
		CompactionEstimatedKeys:  100000,
		CompactionMaxSSTableSize: 2 * 1024 * 1024,
	}
}

// sstableRef tracks the reference count of active iterators using an SSTable.
type sstableRef struct {
	// reader is the underlying sstable reader instance.
	reader *sstable.Reader
	// refs is the active reader references count.
	refs int
	// obsolete is marked true when compaction has replaced this file.
	obsolete bool
}

// dbEngine is the concrete implementation of the Engine interface.
//
// Lock Hierarchy:
//
// To prevent deadlock, locks must ALWAYS be acquired in this order:
//  1. engine.writeMu (serializes concurrent WriteBatch pipeline entries)
//  2. engine.mu (protects overall engine state and memory queues)
//  3. engine.sstRefsMu (lightweight ref-counting mutex for pinning sstable files)
type dbEngine struct {
	// dir is the base database directory.
	dir string
	// walDir is the subdirectory where WAL files are kept.
	walDir string
	// opts stores the engine options configuration.
	opts Options

	// mu synchronizes access to all engine state fields below.
	mu sync.RWMutex

	// lock is the exclusive directory lock closer.
	lock io.Closer

	// wal is the active Write-Ahead Log writer.
	wal *wal.LogWriter
	// activeWALSegmentID is the segment ID of the active WAL writer.
	activeWALSegmentID int
	// memtable is the active in-memory skip list.
	memtable *memtable.SkipList

	// immMemtables is a queue of read-only frozen memtables currently flushing to disk.
	immMemtables []*memtable.SkipList
	// immWALSegmentIDs stores the WAL segment IDs corresponding to the memtables in the queue.
	immWALSegmentIDs []int

	// levels maps Level ID to the sorted slice of active SSTable readers.
	levels map[int][]*sstable.Reader

	// sstRefs coordinates reference counting to keep obsoleted files open for active iterators.
	// Access to sstRefs is protected by sstRefsMu (not the main mu), allowing pin/unpin
	// to avoid acquiring a full write lock during reads.
	sstRefs   map[*sstable.Reader]*sstableRef
	sstRefsMu sync.Mutex

	// manifestMu serializes writes to the manifest file to prevent concurrent out-of-order writes.
	manifestMu sync.Mutex

	// writeMu serializes foreground writes (Put/Delete/WriteBatch) to ensure WAL append order
	// matches memtable apply order, preventing out-of-order writes.
	writeMu sync.Mutex

	// nextSegmentID tracks the next unique ID for WAL/SSTable files.
	nextSegmentID int
	// flushedSegmentID is the highest WAL segment that has been durably flushed to an SSTable.
	// It is used as the WAL replay watermark; only updated by flushWorker.
	flushedSegmentID int

	// flushChan triggers background memtable flushes.
	flushChan chan struct{}
	// flushCloseChan signals the background flush worker to stop.
	flushCloseChan chan struct{}
	// compactChan triggers background compactions.
	compactChan chan struct{}
	// compactCloseChan signals the background compaction worker to stop.
	compactCloseChan chan struct{}

	// flushCond throttles writes when both active and immutable memtables are full.
	flushCond *sync.Cond

	// flushWg tracks the flush worker lifecycle.
	flushWg sync.WaitGroup
	// compactWg tracks the compaction worker lifecycle.
	compactWg sync.WaitGroup

	// bgErr records background worker errors to prevent further writes.
	bgErr error
	// isCompacting tracks if a compaction is currently running.
	isCompacting bool
	// isClosing tracks if Close was invoked.
	isClosing bool
	// iterWg coordinates graceful shutdown by waiting for active user iterators and Gets.
	iterWg sync.WaitGroup
	// writesInFlight tracks concurrent active WriteBatch executions.
	writesInFlight sync.WaitGroup
}

// NewEngine opens or creates a new storage engine instance in the specified directory.
//
//nolint:gocritic // opts is passed by value to avoid external mutation of options
func NewEngine(dir string, opts Options) (Engine, error) {
	walDir := filepath.Join(dir, "wal")
	if err := os.MkdirAll(walDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create WAL directory: %w", err)
	}

	// Acquire exclusive lock on base directory to prevent dual-open corruption.
	lock, err := utils.LockDirectory(dir)
	if err != nil {
		return nil, err
	}

	success := false
	defer func() {
		if !success {
			_ = lock.Close()
		}
	}()

	// Clean up any stale temp manifests
	tmpManifestPath := filepath.Join(dir, "manifest.tmp")
	if fi, err := os.Stat(tmpManifestPath); err == nil && !fi.IsDir() {
		if err := os.Remove(tmpManifestPath); err != nil && !os.IsNotExist(err) {
			slog.Warn("failed to remove stale temp manifest during engine init", "path", tmpManifestPath, "error", err)
		}
	}

	manifest, err := loadManifest(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to load manifest: %w", err)
	}

	// Clean up any orphaned SSTable files not referenced in the manifest
	if err := cleanupOrphanedSSTables(dir, manifest); err != nil {
		return nil, fmt.Errorf("failed to cleanup orphaned SSTables: %w", err)
	}

	sstRefs := make(map[*sstable.Reader]*sstableRef)
	levels, err := openManifestLevels(dir, manifest.Levels, sstRefs)
	if err != nil {
		return nil, err
	}

	// Replay WAL segments to reconstruct in-memory state after a crash.
	recoveryMem := memtable.NewSkipList(math.MaxInt64, opts.MemTableMaxLevel)
	highestWALSegmentID, err := wal.Replay(walDir, manifest.FlushedSegmentID, recoveryMem)
	if err != nil {
		closeOpenedLevels(levels)
		return nil, fmt.Errorf("failed to replay WAL: %w", err)
	}

	if opts.Metrics == nil {
		opts.Metrics = nopMetrics{}
	}
	if opts.MaxImmMemtables <= 0 && !opts.AllowZeroMaxImmMemtables {
		opts.MaxImmMemtables = 2
	}

	engineInstance := &dbEngine{
		dir:              dir,
		walDir:           walDir,
		opts:             opts,
		lock:             lock,
		levels:           levels,
		sstRefs:          sstRefs,
		nextSegmentID:    manifest.NextSegmentID,
		flushedSegmentID: manifest.FlushedSegmentID,
		flushChan:        make(chan struct{}, 1),
		flushCloseChan:   make(chan struct{}),
		compactChan:      make(chan struct{}, 1),
		compactCloseChan: make(chan struct{}),
	}
	engineInstance.flushCond = sync.NewCond(&engineInstance.mu)

	// Recover active WAL and MemTable state.
	if err := engineInstance.recoverActiveState(recoveryMem, manifest, highestWALSegmentID); err != nil {
		closeOpenedLevels(levels)
		return nil, err
	}

	// Launch background workers.
	engineInstance.flushWg.Add(1)
	go engineInstance.flushWorker()

	engineInstance.compactWg.Add(1)
	go engineInstance.compactionWorker()

	success = true
	return engineInstance, nil
}

// openManifestLevels opens all SSTables listed in the manifest and registers them in the ref map.
func openManifestLevels(dir string, manifestLevels map[int][]string, sstRefs map[*sstable.Reader]*sstableRef) (map[int][]*sstable.Reader, error) {
	levels := make(map[int][]*sstable.Reader)
	levels[levelZero] = nil
	levels[levelOne] = nil

	for level, filenames := range manifestLevels {
		readers := make([]*sstable.Reader, 0, len(filenames))
		for _, name := range filenames {
			if !isSafeBasename(name) {
				levels[level] = readers
				closeOpenedLevels(levels)
				return nil, fmt.Errorf("unsafe SSTable filename in manifest: %q", name)
			}
			path := filepath.Join(dir, name)
			sstableReader, err := sstable.Open(path)
			if err != nil {
				levels[level] = readers
				closeOpenedLevels(levels)
				return nil, fmt.Errorf("failed to open SSTable %s: %w", path, err)
			}
			readers = append(readers, sstableReader)
			sstRefs[sstableReader] = &sstableRef{reader: sstableReader, refs: 0, obsolete: false}
		}
		levels[level] = readers
	}
	return levels, nil
}

// closeOpenedLevels closes all opened readers registered in the levels map.
func closeOpenedLevels(levels map[int][]*sstable.Reader) {
	for _, readerList := range levels {
		for _, openedReader := range readerList {
			_ = openedReader.Close()
		}
	}
}

// cleanupOrphanedSSTables removes SSTable files from disk that are not referenced in the manifest.
func cleanupOrphanedSSTables(dir string, manifest *Manifest) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	activeSSTs := make(map[string]struct{})
	for _, levelSSTs := range manifest.Levels {
		for _, sst := range levelSSTs {
			activeSSTs[sst] = struct{}{}
		}
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if filepath.Ext(name) == ".sst" {
			if _, active := activeSSTs[name]; !active {
				path := filepath.Join(dir, name)
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					slog.Warn("failed to remove orphaned SSTable", "path", path, "error", err)
				}
			}
		}
	}
	return nil
}

// recoverActiveState initializes the active WAL and MemTable from the replayed/recovered state.
func (engine *dbEngine) recoverActiveState(recoveryMem *memtable.SkipList, manifest *Manifest, highestWALSegmentID int) error {
	var err error
	if recoveryMem.Size() > engine.opts.MaxMemTableSize {
		// Recovery memtable exceeded the size limit: flush it directly to L0.
		sstableFilename := fmt.Sprintf("%06d.sst", engine.nextSegmentID)
		sstablePath := filepath.Join(engine.dir, sstableFilename)

		sstableReader, err := engine.writeMemTableToSSTable(sstablePath, recoveryMem)
		if err != nil {
			return fmt.Errorf("failed to flush recovery memtable: %w", err)
		}

		engine.levels[levelZero] = append([]*sstable.Reader{sstableReader}, engine.levels[levelZero]...)
		manifest.Levels[levelZero] = append([]string{sstableFilename}, manifest.Levels[levelZero]...)
		engine.sstRefs[sstableReader] = &sstableRef{reader: sstableReader, refs: 0, obsolete: false}

		engine.nextSegmentID++
		engine.activeWALSegmentID = engine.nextSegmentID
		engine.nextSegmentID++

		manifest.NextSegmentID = engine.nextSegmentID
		manifest.FlushedSegmentID = highestWALSegmentID
		engine.flushedSegmentID = highestWALSegmentID
		if err := writeManifest(engine.dir, manifest); err != nil {
			_ = sstableReader.Close()
			if err := os.Remove(sstablePath); err != nil && !os.IsNotExist(err) {
				slog.Warn("failed to clean up sstable after manifest write error during recovery", "path", sstablePath, "error", err)
			}
			return fmt.Errorf("failed to save manifest during recovery flush: %w", err)
		}

		cleanupWALFiles(engine.walDir, highestWALSegmentID)

		engine.memtable = memtable.NewSkipList(engine.opts.MaxMemTableSize, engine.opts.MemTableMaxLevel)
		engine.wal, err = createWALWriter(engine.walDir, engine.activeWALSegmentID, engine.opts.WALOptions)
		if err != nil {
			return fmt.Errorf("failed to initialize active WAL writer: %w", err)
		}
	} else {
		// Recovery memtable fits in memory:
		engine.memtable = recoveryMem

		if highestWALSegmentID <= manifest.FlushedSegmentID {
			engine.activeWALSegmentID = engine.nextSegmentID
			engine.nextSegmentID++
			manifest.NextSegmentID = engine.nextSegmentID
			if err := writeManifest(engine.dir, manifest); err != nil {
				return fmt.Errorf("failed to initialize active WAL writer: failed to save manifest: %w", err)
			}
		} else {
			// Resume from the highest replayed WAL segment.
			engine.activeWALSegmentID = highestWALSegmentID
		}

		engine.wal, err = createWALWriter(engine.walDir, engine.activeWALSegmentID, engine.opts.WALOptions)
		if err != nil {
			return fmt.Errorf("failed to resume active WAL writer: %w", err)
		}
		if engine.activeWALSegmentID >= engine.nextSegmentID {
			engine.nextSegmentID = engine.activeWALSegmentID + 1
			manifest.NextSegmentID = engine.nextSegmentID
			if err := writeManifest(engine.dir, manifest); err != nil {
				return fmt.Errorf("failed to resume active WAL writer: failed to save manifest: %w", err)
			}
		}
	}
	return nil
}

// writeMemTableToSSTableWithKeys dumps the contents of a MemTable SkipList to a new SSTable file with the given expected keys pre-allocation.
func writeMemTableToSSTableWithKeys(path string, mem *memtable.SkipList, expectedKeys int, writerOpts ...sstable.WriterOption) (*sstable.Reader, error) {
	sstableWriter, err := sstable.NewWriter(path, expectedKeys, writerOpts...)
	if err != nil {
		return nil, err
	}

	iterator := mem.NewIterator()
	for iterator.Valid() {
		if err := sstableWriter.Add(iterator.Key(), iterator.Value(), OpTypeFromIsDeleted(iterator.IsDeleted()).Opcode()); err != nil {
			_ = sstableWriter.Close()
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				slog.Warn("failed to clean up partial sstable on write error", "path", path, "error", err)
			}
			return nil, err
		}
		iterator.Next()
	}

	if err := sstableWriter.Close(); err != nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			slog.Warn("failed to clean up sstable on close error", "path", path, "error", err)
		}
		return nil, err
	}

	return sstable.Open(path)
}

// writeMemTableToSSTable dumps the contents of a MemTable SkipList to a new SSTable file using engine options.
func (engine *dbEngine) writeMemTableToSSTable(path string, mem *memtable.SkipList) (*sstable.Reader, error) {
	expectedKeys := engine.opts.FlushEstimatedKeys
	if expectedKeys <= 0 {
		expectedKeys = 10000
	}
	return writeMemTableToSSTableWithKeys(path, mem, expectedKeys, engine.sstableWriterOptions()...)
}

// sstableWriterOptions returns the SSTable writer options derived from the
// engine options. It is empty unless a test or benchmark knob is set.
func (engine *dbEngine) sstableWriterOptions() []sstable.WriterOption {
	if engine.opts.BloomBitsPerKey > 0 {
		return []sstable.WriterOption{sstable.WithBloomBitsPerKey(engine.opts.BloomBitsPerKey)}
	}
	return nil
}

// Put writes a single key-value record to the engine.
func (engine *dbEngine) Put(ctx context.Context, key, value []byte) error {
	return engine.WriteBatch(ctx, []Op{
		{Type: OpPut, Key: key, Value: value},
	})
}

// Delete logically deletes a key by appending a tombstone record.
func (engine *dbEngine) Delete(ctx context.Context, key []byte) error {
	return engine.WriteBatch(ctx, []Op{
		{Type: OpDelete, Key: key, Value: nil},
	})
}

// validateOperations checks constraints on WriteBatch parameters and calculates cumulative size.
func validateOperations(operations []Op) (int64, error) {
	var size int64
	for _, operation := range operations {
		if len(operation.Key) == 0 {
			return 0, ErrEmptyKey
		}
		switch operation.Type {
		case OpPut:
			size += int64(len(operation.Key) + len(operation.Value))
		case OpDelete:
			size += int64(len(operation.Key))
		default:
			return 0, fmt.Errorf("invalid write operation type: %v", operation.Type)
		}
	}
	return size, nil
}

// freezeActiveMemTable freezes the current active memtable and active WAL.
// It swaps them in memory and returns the old WAL writer and the new segment ID to be committed.
// Must be called with engine.mu held.
func (engine *dbEngine) freezeActiveMemTable() (oldWAL *wal.LogWriter, newSegmentID int) {
	// Freeze the active memtable and append it to the queue.
	engine.immMemtables = append(engine.immMemtables, engine.memtable)
	engine.immWALSegmentIDs = append(engine.immWALSegmentIDs, engine.activeWALSegmentID)

	oldWAL = engine.wal
	engine.wal = nil

	newSegmentID = engine.nextSegmentID
	engine.nextSegmentID++

	// Initialize a fresh active memtable and update active WAL segment ID.
	engine.memtable = memtable.NewSkipList(engine.opts.MaxMemTableSize, engine.opts.MemTableMaxLevel)
	engine.activeWALSegmentID = newSegmentID

	return oldWAL, newSegmentID
}

// commitRotation closes the old WAL segment, initializes the new WAL segment,
// and writes the updated manifest to disk.
// Must be called WITHOUT holding engine.mu.
func (engine *dbEngine) commitRotation(oldWAL *wal.LogWriter, newSegmentID int) error {
	// Close the old WAL segment.
	if err := oldWAL.Close(); err != nil {
		engine.mu.Lock()
		engine.bgErr = err
		// Restore activeWAL so it is not permanently nil and can be closed on shutdown
		if engine.wal == nil {
			engine.wal = oldWAL
		}
		engine.flushCond.Broadcast()
		engine.mu.Unlock()
		return err
	}

	// Initialize the new WAL segment.
	newWAL, err := createWALWriter(engine.walDir, newSegmentID, engine.opts.WALOptions)
	if err != nil {
		engine.mu.Lock()
		engine.bgErr = err
		engine.flushCond.Broadcast()
		engine.mu.Unlock()
		return err
	}

	engine.manifestMu.Lock()
	engine.mu.Lock()
	engine.wal = newWAL
	manifest := &Manifest{
		NextSegmentID: engine.nextSegmentID,
		Levels:        engine.manifestLevels(),
	}
	engine.mu.Unlock()

	writeErr := writeManifest(engine.dir, manifest)
	engine.manifestMu.Unlock()

	engine.mu.Lock()
	if writeErr != nil {
		engine.bgErr = writeErr
		engine.flushCond.Broadcast()
		engine.mu.Unlock()
		return writeErr
	}

	// Signal the background flush worker.
	select {
	case engine.flushChan <- struct{}{}:
	default:
	}
	engine.mu.Unlock()

	return nil
}

// WriteBatch writes multiple operations atomically to the WAL and memtable.
func (engine *dbEngine) WriteBatch(ctx context.Context, operations []Op) error {
	if len(operations) == 0 {
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	batchRawSize, err := validateOperations(operations)
	if err != nil {
		return err
	}

	batchSize := batchRawSize
	if engine.opts.MaxMemTableSize > 1024 {
		batchSize += int64(len(operations)) * 64
	}

	if batchSize > engine.opts.MaxMemTableSize {
		return fmt.Errorf("batch size %d exceeds MaxMemTableSize %d", batchSize, engine.opts.MaxMemTableSize)
	}

	engine.mu.Lock()
	if engine.isClosing {
		engine.mu.Unlock()
		return ErrEngineClosed
	}
	if engine.bgErr != nil {
		engine.mu.Unlock()
		return engine.bgErr
	}
	engine.writesInFlight.Add(1)
	engine.mu.Unlock()

	defer engine.writesInFlight.Done()

	engine.writeMu.Lock()
	defer engine.writeMu.Unlock()

	// Spawn a context watcher goroutine that wakes up the condition variable
	// if the context gets cancelled or hits its deadline while we are stalled.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			engine.mu.Lock()
			engine.flushCond.Broadcast()
			engine.mu.Unlock()
		case <-done:
		}
	}()

	engine.mu.Lock()

	for {
		if err := ctx.Err(); err != nil {
			engine.mu.Unlock()
			return err
		}
		if engine.bgErr != nil {
			engine.mu.Unlock()
			return engine.bgErr
		}
		if engine.isClosing {
			engine.mu.Unlock()
			return ErrEngineClosed
		}

		// If the batch would overflow the active memtable, freeze it and rotate.
		if engine.memtable.Size()+batchSize > engine.opts.MaxMemTableSize {
			if len(engine.immMemtables) >= engine.opts.MaxImmMemtables {
				stallStart := time.Now()
				engine.flushCond.Wait()
				engine.opts.Metrics.RecordWriteStall(time.Since(stallStart).Milliseconds())
				continue
			}

			oldWAL, newSegmentID := engine.freezeActiveMemTable()
			engine.mu.Unlock()

			if err := engine.commitRotation(oldWAL, newSegmentID); err != nil {
				return err
			}
			engine.mu.Lock()
			continue
		}
		break
	}

	// Build the WAL records for this batch.
	walRecords := make([]*wal.Record, 0, len(operations))
	for _, operation := range operations {
		walRecords = append(walRecords, &wal.Record{
			Opcode: operation.Type.Opcode(),
			Key:    operation.Key,
			Value:  operation.Value,
		})
	}

	activeWAL := engine.wal
	if activeWAL == nil {
		engine.mu.Unlock()
		return ErrActiveWALNil
	}
	engine.mu.Unlock()

	if err := activeWAL.AppendBatch(walRecords); err != nil {
		engine.mu.Lock()
		engine.bgErr = err
		engine.flushCond.Broadcast()
		engine.mu.Unlock()
		return fmt.Errorf("failed to append batch to WAL: %w", err)
	}

	engine.mu.Lock()

	// Guard against a background error while lock was dropped.
	if engine.bgErr != nil {
		engine.mu.Unlock()
		return engine.bgErr
	}

	for _, operation := range operations {
		var opErr error
		if operation.Type == OpPut {
			opErr = engine.memtable.Put(operation.Key, operation.Value)
		} else {
			opErr = engine.memtable.Delete(operation.Key)
		}
		if opErr != nil {
			engine.bgErr = fmt.Errorf("failed to apply operation to memtable: %w", opErr)
			engine.flushCond.Broadcast()
			engine.mu.Unlock()
			return engine.bgErr
		}
	}

	engine.mu.Unlock()
	return nil
}

// Get retrieves a key-value record from memory or SSTable files.
func (engine *dbEngine) Get(key []byte) ([]byte, error) {
	if len(key) == 0 {
		return nil, ErrEmptyKey
	}

	engine.mu.RLock()
	if engine.bgErr != nil {
		engine.mu.RUnlock()
		return nil, engine.bgErr
	}
	if engine.isClosing {
		engine.mu.RUnlock()
		return nil, ErrEngineClosed
	}

	engine.iterWg.Add(1)
	defer engine.iterWg.Done()

	// Search active memtable.
	value, found, deleted, err := engine.memtable.Get(key)
	if err != nil {
		engine.mu.RUnlock()
		return nil, err
	}
	if found {
		engine.mu.RUnlock()
		if deleted {
			return nil, ErrKeyNotFound
		}
		return value, nil
	}

	// Search queue of immutable memtables (newest to oldest).
	for i := len(engine.immMemtables) - 1; i >= 0; i-- {
		imm := engine.immMemtables[i]
		value, found, deleted, err := imm.Get(key)
		if err != nil {
			engine.mu.RUnlock()
			return nil, err
		}
		if found {
			engine.mu.RUnlock()
			if deleted {
				return nil, ErrKeyNotFound
			}
			return value, nil
		}
	}

	level0 := make([]*sstable.Reader, 0, len(engine.levels[levelZero]))
	level0 = append(level0, engine.levels[levelZero]...)

	level1 := make([]*sstable.Reader, 0, len(engine.levels[levelOne]))
	level1 = append(level1, engine.levels[levelOne]...)

	// Pin all snapshotted readers using the lightweight sstRefsMu while holding RLock.
	pinned := engine.pinReaders(level0, level1)

	engine.mu.RUnlock()

	probed := 0
	defer func() {
		engine.opts.Metrics.RecordReadAmplification(probed)
		engine.unpinReaders(pinned)
	}()

	value, found, deleted, probed, err = searchLevels(level0, level1, key, !engine.opts.DisableBloomFilter)
	if err != nil {
		return nil, err
	}
	if found {
		if deleted {
			return nil, ErrKeyNotFound
		}
		return value, nil
	}

	return nil, ErrKeyNotFound
}

// Scan returns a prefix-filtering iterator sorted by key.
func (engine *dbEngine) Scan(prefix []byte) (Iterator, error) {
	engine.mu.RLock()
	if engine.isClosing {
		engine.mu.RUnlock()
		return nil, ErrEngineClosed
	}
	if engine.bgErr != nil {
		bgErr := engine.bgErr
		engine.mu.RUnlock()
		return nil, bgErr
	}

	level0 := make([]*sstable.Reader, 0, len(engine.levels[levelZero]))
	level0 = append(level0, engine.levels[levelZero]...)

	level1 := make([]*sstable.Reader, 0, len(engine.levels[levelOne]))
	level1 = append(level1, engine.levels[levelOne]...)

	// Build memtable list newest-to-oldest so the merge iterator's first-match
	// tie-break correctly resolves duplicate keys to the most recent write.
	memtables := make([]*memtable.SkipList, 0, 1+len(engine.immMemtables))
	memtables = append(memtables, engine.memtable)
	for i := len(engine.immMemtables) - 1; i >= 0; i-- {
		memtables = append(memtables, engine.immMemtables[i])
	}

	pinned := engine.pinReaders(level0, level1)
	engine.iterWg.Add(1)
	engine.mu.RUnlock()

	iter, err := engine.scanInternal(prefix, level0, level1, memtables, pinned)
	if err != nil {
		engine.unpinReaders(pinned)
		engine.iterWg.Done()
		return nil, err
	}
	return iter, nil
}

// Close flushes in-memory contents and safely releases lock and worker resources.
func (engine *dbEngine) Close() error {
	engine.mu.Lock()
	if engine.isClosing {
		engine.mu.Unlock()
		return nil
	}
	engine.isClosing = true
	engine.mu.Unlock()

	// Wait for all in-flight WriteBatch calls to finish.
	engine.writesInFlight.Wait()

	// Wait for all active user iterators and Gets to release their pinned readers.
	engine.iterWg.Wait()

	// Trigger a final flush of the active memtable if it holds any data.
	engine.mu.Lock()
	if engine.memtable.Size() > 0 && engine.bgErr == nil {
		for len(engine.immMemtables) >= engine.opts.MaxImmMemtables && engine.opts.MaxImmMemtables > 0 {
			engine.flushCond.Wait()
		}

		engine.immMemtables = append(engine.immMemtables, engine.memtable)
		engine.immWALSegmentIDs = append(engine.immWALSegmentIDs, engine.activeWALSegmentID)

		if engine.wal != nil {
			if err := engine.wal.Close(); err != nil && engine.bgErr == nil {
				engine.bgErr = err
			}
			engine.wal = nil
		}

		engine.memtable = memtable.NewSkipList(engine.opts.MaxMemTableSize, engine.opts.MemTableMaxLevel)

		select {
		case engine.flushChan <- struct{}{}:
		default:
		}
	}
	engine.mu.Unlock()

	// Signal both workers to terminate.
	close(engine.flushCloseChan)
	close(engine.compactCloseChan)

	engine.flushWg.Wait()
	engine.compactWg.Wait()

	engine.mu.Lock()
	defer engine.mu.Unlock()

	if engine.wal != nil {
		if err := engine.wal.Close(); err != nil && engine.bgErr == nil {
			engine.bgErr = err
		}
		engine.wal = nil
	}

	if engine.lock != nil {
		_ = engine.lock.Close()
	}

	engine.sstRefsMu.Lock()
	for sstableReader := range engine.sstRefs {
		_ = sstableReader.Close()
	}
	engine.sstRefsMu.Unlock()

	return engine.bgErr
}

// pinSSTable increments the active reference count for the given SSTable reader.
// Must be called with sstRefsMu held.
func (engine *dbEngine) pinSSTable(sstableReader *sstable.Reader) {
	if ref, ok := engine.sstRefs[sstableReader]; ok {
		ref.refs++
	}
}

// unpinSSTable decrements the active reference count for the given SSTable reader.
// Must be called with sstRefsMu held.
func (engine *dbEngine) unpinSSTable(sstableReader *sstable.Reader) {
	if ref, ok := engine.sstRefs[sstableReader]; ok {
		ref.refs--
		if ref.refs == 0 && ref.obsolete {
			_ = sstableReader.Close()
			filePath := sstableReader.FilePath()
			if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
				slog.Warn("failed to remove obsolete SSTable", "path", filePath, "error", err)
			}
			delete(engine.sstRefs, sstableReader)
		}
	}
}

// pinReaders pins all SSTable readers from both levels and returns the pinned slice.
// Acquires sstRefsMu internally.
func (engine *dbEngine) pinReaders(level0, level1 []*sstable.Reader) []*sstable.Reader {
	pinned := make([]*sstable.Reader, 0, len(level0)+len(level1))
	engine.sstRefsMu.Lock()
	for _, r := range level0 {
		engine.pinSSTable(r)
		pinned = append(pinned, r)
	}
	for _, r := range level1 {
		engine.pinSSTable(r)
		pinned = append(pinned, r)
	}
	engine.sstRefsMu.Unlock()
	return pinned
}

// unpinReaders releases the reference counts for all pinned SSTable readers.
// Acquires sstRefsMu internally.
func (engine *dbEngine) unpinReaders(pinned []*sstable.Reader) {
	engine.sstRefsMu.Lock()
	for _, r := range pinned {
		engine.unpinSSTable(r)
	}
	engine.sstRefsMu.Unlock()
}

// searchLevels searches L0 and L1 SSTable readers for a key.
// Returns the value, whether it was found, whether it was deleted, the number
// of files probed, and any I/O error. When useBloom is false the Bloom filter
// check is skipped and every candidate file is searched.
func searchLevels(level0, level1 []*sstable.Reader, key []byte, useBloom bool) (value []byte, found, deleted bool, probed int, err error) {
	// Search Level 0 SSTables (overlapping ranges, search newest to oldest).
	for _, sstableReader := range level0 {
		probed++
		if !useBloom || sstableReader.BloomMayContain(key) {
			value, found, deleted, err = sstableReader.Get(key)
			if err != nil {
				return nil, false, false, probed, err
			}
			if found {
				return value, true, deleted, probed, nil
			}
		}
	}

	// Search Level 1 SSTables (non-overlapping ranges, binary search on MaxKey).
	if len(level1) > 0 {
		index := sort.Search(len(level1), func(i int) bool {
			return bytes.Compare(level1[i].MaxKey(), key) >= 0
		})
		if index < len(level1) {
			sstableReader := level1[index]
			if bytes.Compare(sstableReader.MinKey(), key) <= 0 {
				probed++
				if !useBloom || sstableReader.BloomMayContain(key) {
					value, found, deleted, err = sstableReader.Get(key)
					if err != nil {
						return nil, false, false, probed, err
					}
					if found {
						return value, true, deleted, probed, nil
					}
				}
			}
		}
	}

	return nil, false, false, probed, nil
}

// manifestLevels builds the file basename mapping required by the atomic manifest writer.
// Must be called with engine.mu held.
func (engine *dbEngine) manifestLevels() map[int][]string {
	mLevels := make(map[int][]string)
	for level, readerList := range engine.levels {
		names := make([]string, 0, len(readerList))
		for _, sstableReader := range readerList {
			names = append(names, filepath.Base(sstableReader.FilePath()))
		}
		mLevels[level] = names
	}
	return mLevels
}

// createWALWriter applies WALOptions configuration functionally to initialize a LogWriter.
func createWALWriter(walDir string, segmentID int, walOptions wal.Options) (*wal.LogWriter, error) {
	var walOpts []wal.Option
	if walOptions.SegmentSizeBytes > 0 {
		walOpts = append(walOpts, wal.WithSegmentSizeBytes(walOptions.SegmentSizeBytes))
	}
	if walOptions.BatchSizeBytes > 0 {
		walOpts = append(walOpts, wal.WithBatchSizeBytes(walOptions.BatchSizeBytes))
	}
	if walOptions.IngestChannelCapacity > 0 {
		walOpts = append(walOpts, wal.WithIngestChannelCapacity(walOptions.IngestChannelCapacity))
	}
	if walOptions.SyncObserver != nil {
		walOpts = append(walOpts, wal.WithSyncObserver(walOptions.SyncObserver))
	}
	return wal.NewLogWriter(walDir, segmentID, walOpts...)
}

// parseSegmentID parses the integer segment ID from a file name (e.g. "000001.sst" or "000001.wal").
func parseSegmentID(filename string) (int, error) {
	base := filepath.Base(filename)
	ext := filepath.Ext(base)
	if ext != ".sst" && ext != ".wal" {
		return 0, fmt.Errorf("invalid segment file extension: %s", ext)
	}
	name := base[:len(base)-len(ext)]
	var segmentID int
	n, err := fmt.Sscanf(name, "%d", &segmentID)
	if err != nil {
		return 0, fmt.Errorf("failed to parse segment ID from %s: %w", filename, err)
	}
	if n != 1 {
		return 0, fmt.Errorf("expected 1 parsed item from segment filename %s, got %d", filename, n)
	}
	return segmentID, nil
}

// cleanupWALFiles deletes WAL segment files with IDs up to and including upToSegmentID.
func cleanupWALFiles(walDir string, upToSegmentID int) {
	entries, err := os.ReadDir(walDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".wal" {
			continue
		}
		segmentID, err := parseSegmentID(entry.Name())
		if err == nil {
			if segmentID <= upToSegmentID {
				filePath := filepath.Join(walDir, entry.Name())
				if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
					slog.Warn("failed to clean up old WAL segment file", "path", filePath, "error", err)
				}
			}
		}
	}
}

// scanInternal creates an Iterator over the given level readers, pinned list, and memtables.
// Must be called with engine.mu RLock NOT held.
func (engine *dbEngine) scanInternal(prefix []byte, level0, level1 []*sstable.Reader, memtables []*memtable.SkipList, pinned []*sstable.Reader) (Iterator, error) {
	// Get iterators for all memtables — memtable.Iterator directly satisfies internalIterator.
	// Callers must pass memtables in newest-to-oldest order so the merge
	// iterator's first-match tie-break correctly resolves duplicate keys.
	var iterators []internalIterator
	for _, m := range memtables {
		iterators = append(iterators, m.NewIteratorAt(prefix))
	}

	// Level 0 SSTable iterators (all files, as L0 ranges overlap).
	for _, sstableReader := range level0 {
		sstableIterator, err := sstableReader.NewIteratorAt(prefix)
		if err != nil {
			for _, it := range iterators {
				it.Close()
			}
			return nil, err
		}
		sstableIterator.Next()
		iterators = append(iterators, sstableIterator)
	}

	// Level 1 SSTable iterators (only files whose key range overlaps the prefix).
	var prefixLimit []byte
	if len(prefix) > 0 {
		prefixLimit = make([]byte, len(prefix))
		copy(prefixLimit, prefix)
		overflowed := true
		for i := len(prefixLimit) - 1; i >= 0; i-- {
			prefixLimit[i]++
			if prefixLimit[i] != 0 {
				overflowed = false
				break
			}
		}
		if overflowed {
			prefixLimit = nil
		}
	}

	for _, sstableReader := range level1 {
		overlap := true
		if len(prefix) > 0 {
			if bytes.Compare(sstableReader.MaxKey(), prefix) < 0 {
				overlap = false
			}
			if len(prefixLimit) > 0 && bytes.Compare(sstableReader.MinKey(), prefixLimit) >= 0 {
				overlap = false
			}
		}
		if overlap {
			sstableIterator, err := sstableReader.NewIteratorAt(prefix)
			if err != nil {
				for _, it := range iterators {
					it.Close()
				}
				return nil, err
			}
			sstableIterator.Next()
			iterators = append(iterators, sstableIterator)
		}
	}

	onClose := func() {
		engine.unpinReaders(pinned)
		engine.iterWg.Done()
	}

	mergingIteratorInstance := &mergingIterator{
		iters:   iterators,
		prefix:  prefix,
		onClose: onClose,
	}
	mergingIteratorInstance.findNext()

	return mergingIteratorInstance, nil
}

// isSafeBasename checks if a filename is a clean, simple basename without path separators or parent directory references.
func isSafeBasename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}

	for i := 0; i < len(name); i++ {
		if name[i] == '/' || name[i] == '\\' {
			return false
		}
	}
	return filepath.Base(name) == name
}
