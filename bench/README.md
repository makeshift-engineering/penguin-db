# penguin-db benchmarks

The full report lives in `docs/benchmarks.md` (written in the final phase). This
file covers the layout and how to run things.

## Layout

| Path | What it is | Dependencies |
|---|---|---|
| `internal/benchutil/` (root module) | Deterministic key/value generators (sequential, uniform, Zipfian, scrambled Zipfian; fixed seeds) and `CountingMetrics`, a `storage.Metrics` implementation that also counts WAL fsyncs | standard library only |
| `internal/storage/**/*_bench_test.go` (root module) | In-package microbenchmarks | standard library only |
| `bench/` (nested module, `bench/go.mod`) | Load generators, baselines and anything with heavy dependencies (HdrHistogram, and later Pebble, go-ycsb, pgx) | its own `go.mod`, `replace` to `../` |
| `bench/internal/latency/` | HdrHistogram latency recorder (p50/p95/p99/p99.9/max, CDF CSV) with a high-resolution clock | HdrHistogram |
| `bench/cmd/engineload/` | Load generator for the embedded engine; prints throughput, latency and engine counters | |
| `bench/scripts/capture-env.sh` | Writes CPU, governor or power plan, RAM, disk, filesystem, kernel, Go and git details | bash; PowerShell on Windows |
| `bench/scripts/bench.sh` | Runner behind the make targets | bash, `benchstat` |
| `bench/results/<date>-<commit>/` | Raw output of every run, with its environment and exact commands | |

The nested module can import `internal/...` packages. Go's internal rule is
based on import paths, and `github.com/makeshift-engineering/penguin-db/bench/...`
is inside the tree rooted at the module path. This was checked with a
negative control: a module outside that path gets "use of internal package
... not allowed".

## Running

```sh
make bench-quick                 # smoke test: every microbenchmark once, plus a short engineload run
make bench                       # microbenchmarks, -count=10 -benchmem, then benchstat
make bench-compare BASE=<ref>    # benchstat BASE vs HEAD, each in a git worktree, runs interleaved
make bench-load                  # end-to-end load (Phase 3)
```

Without `make`, run `bash bench/scripts/bench.sh quick|full|compare <ref>|load`.
Set `BENCH_DATA_DIR` to choose the disk the engines write to; every run gets a
fresh directory under it.

`benchstat` comes from `go install golang.org/x/perf/cmd/benchstat@latest`.

## Durability

The engine fsyncs the WAL before acknowledging every write, and there is no
option to turn that off. Every write number from this suite is therefore for
fsynced writes.

## Test and benchmark knobs

All of them default to off, and unit tests check that the defaults leave
behaviour unchanged.

| Knob | Where | Purpose |
|---|---|---|
| `wal.Options.SyncObserver` / `wal.WithSyncObserver` | WAL writer, forwarded by `storage.Options.WALOptions` | counts fsyncs, tickets and bytes per group commit |
| `sstable.WithBloomBitsPerKey`, `compactor.WithBloomBitsPerKey`, `storage.Options.BloomBitsPerKey` | SSTable writer, compactor, engine | vary Bloom filter size (default 10 bits per key) |
| `storage.Options.DisableBloomFilter` | engine read path | skip the Bloom check on Get (filters are still written) |

Two experiments use existing options instead of new knobs:

* Group commit off: `WALOptions.BatchSizeBytes = 1`. The batch worker always
  takes the first ticket and rejects any second one, so each fsync covers one
  ticket (`TestSyncObserver_OneByteBatchDisablesGroupCommit`).
* Compaction paused: `CompactionThreshold` set very high, so L0 never reaches
  the trigger.

## Clock resolution on Windows

Go's monotonic clock on Windows advances in steps of about 0.5 ms, so per-op
latencies measured with `time.Now` read as 0 for anything faster.
`bench/internal/latency` reads `QueryPerformanceCounter` on Windows and the Go
monotonic clock elsewhere. `testing.B` ns/op figures are not affected, because
they divide one long interval by many operations.
