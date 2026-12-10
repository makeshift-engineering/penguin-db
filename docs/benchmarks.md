# PenguinDB benchmarks

This report covers the storage engine, the SQL gateway and the storage
service, measured against Pebble (embedded, same KV interface) and
PostgreSQL 18.7 (same SQL over the simple protocol). Every number below
comes from a file under `bench/results/`; the file is named next to each
table. Anything not run is listed under [Not measured](#not-measured).

**Durability.** Every write number in this report is for writes that were
flushed to the device before they were acknowledged:

| System | Setting |
|---|---|
| penguin | the WAL is fsynced before every write is acknowledged; there is no option to turn that off |
| Pebble | every `Set` and every batch `Commit` uses `pebble.Sync` |
| PostgreSQL | `fsync=on`, `synchronous_commit=on`, `wal_sync_method=fsync` (see [PostgreSQL calibration](#postgresql-calibration)) |

On this machine one fsync (Go's `File.Sync`, which is `FlushFileBuffers` on
Windows) takes about 0.8 ms, so roughly 1,200 flushes per second is the
ceiling for anything that flushes once per write.

## Contents

- [Environment](#environment)
- [Method](#method)
- [Reproducing](#reproducing)
- [Phase 1: microbenchmarks](#phase-1-microbenchmarks)
- [Phase 2: design experiments](#phase-2-design-experiments)
- [Phase 3: end to end](#phase-3-end-to-end)
- [Phase 4: head to head](#phase-4-head-to-head)
- [Findings, ranked by impact](#findings-ranked-by-impact)
- [Resume claims](#resume-claims)
- [Not measured](#not-measured)
- [Time budget and what was shrunk](#time-budget-and-what-was-shrunk)

## Environment

Captured by `bench/scripts/capture-env.sh` into `env.txt` in every results
directory.

| | |
|---|---|
| CPU | Intel Core i5-11400H, 6 cores, 12 threads, 2.69 GHz base |
| Memory | 15.7 GiB |
| Disk | Micron 2400 NVMe SSD (512 GB), NTFS, data in the system temp directory |
| OS | Windows 11, build 26300 |
| Power | on AC, Windows "Turbo" power plan |
| Antivirus | Microsoft Defender real-time protection on (not excluded) |
| Go | 1.26.7 windows/amd64, `GOMAXPROCS` unset (12) |
| Page cache | warm; Windows has no unprivileged way to drop the standby list, so there are no cold-cache runs |
| Clock | per-operation latencies use `QueryPerformanceCounter` (`bench/internal/latency`); Go's monotonic clock on Windows steps in about 0.5 ms |

This is a laptop. Absolute numbers will differ on a server with a
power-loss-protected SSD, where fsync is much cheaper; the ratios between
systems that all fsync are the more portable result.

## Method

- **Tools.** `testing.B` microbenchmarks summarised with `benchstat`;
  load generators in the nested `bench/` module (`engineload`, `kvload`,
  `sqlload`, `ycsb` on go-ycsb's core workload, `experiments`) recording
  latency in HdrHistogram; CPU profiles from the servers' pprof endpoint.
- **Determinism.** Keys and values come from fixed-seed generators
  (`internal/benchutil`); every run writes to a fresh data directory.
- **Counting.** `benchutil.CountingMetrics` implements the engine's metrics
  interface and also counts WAL fsyncs, bytes written by flush and
  compaction, SSTables probed per Get and write stalls. The test-only knobs
  it needs (fsync observer, Bloom bits per key, Bloom bypass) default to off
  and have tests showing the defaults leave behaviour unchanged.
- **Variance.** Microbenchmarks run `-count=10`; rows whose benchstat
  spread was above 5% were rerun with `-count=20` (results below). The WAL,
  stall, recovery and segment-ID experiments run 3 repetitions and report
  medians; the sparse-index comparison runs 10 to 20 interleaved rounds;
  the Bloom and compaction experiments ran once. Phase 4 runs 3
  repetitions per point and reports medians. Phase 3 points are single
  runs (see [Time budget](#time-budget-and-what-was-shrunk)).
- **Records.** Each results directory holds `env.txt` (machine and commit)
  and `commands.txt` (exact commands). Directory names are
  `<date>-<commit the binaries were built from>`.
- **Engine unchanged.** No engine code was changed by this work. Where a
  bug got in the way of measuring (finding F1), the benchmarks use an
  existing option to avoid it, and say so.
- **F1 workaround in effect.** Unless stated otherwise, every benchmark
  that writes while compaction can run sets
  `CompactionMaxSSTableSize = benchutil.SingleOutputCompactionBytes` (1 TiB)
  so each compaction writes a single file. With the default (2 MiB) the
  engine loses acknowledged writes (F1). The penguin-storage process is
  started with the same setting through its config file.

## Reproducing

```sh
go install golang.org/x/perf/cmd/benchstat@latest
make bench                          # Phase 1: -count=10 microbenchmarks + benchstat
bash bench/scripts/bench.sh experiments   # Phase 2 (BENCH_COMPACTION_ARGS="-keys 10000019 -thresholds 2,4,8 -max-load-time 5m -max-settle-time 5m")
make bench-load                     # Phase 3 (set PENGUIN_PG_DSN to include PostgreSQL)
bash bench/scripts/bench.sh engines # Phase 4
python bench/plot/plot.py bench/results docs/images/benchmarks
python bench/plot/layers.py <results>/phase3/profiles <results>/phase3/pprof-layers.csv
```

Pebble needs cgo. On this machine cgo works from PowerShell but not from
Git Bash, so the Phase 3 and 4 binaries were built from PowerShell with
`CGO_ENABLED=1 go build -trimpath`; the exact commands are in each
`commands.txt`. PostgreSQL is started by `bench/scripts/postgres.sh`
(`PG_HOME=<install> bash bench/scripts/postgres.sh start default|tuned`).

The headline numbers (Phase 4, penguin against Pebble) come from:

```sh
bash bench/scripts/bench.sh engines
```

## Phase 1: microbenchmarks

`bench/results/2026-12-10-4646da0/full-123413.benchstat.txt` (`-count=10`,
`-benchtime=1s`), built at 4646da0. Every Put and WriteBatch is one fsynced
WAL write.

| Benchmark | Time/op | Notes |
|---|---|---|
| Put, 16 B to 4 KiB values, sequential or random keys | 841.5 µs to 876.5 µs | flat across value size: the fsync dominates |
| PutParallel, 1 / 4 / 16 / 64 writers | 855.1 / 836.7 / 830.7 / 835.5 µs per op | no gain from concurrency (finding F2) |
| WriteBatch, 1 / 10 / 100 / 1000 ops | 836.5 µs / 837.0 µs / 936.4 µs / 4.035 ms | 1000 ops: 27.4 MiB/s, about 4.0 µs per key |
| GetHit: memtable / L0 SSTable / compacted SSTable | 328.9 ns / 80.57 µs / 79.77 µs | |
| GetMiss: Bloom on / off | 113.4 µs / 361.3 µs | |
| ScanPrefix, 10 / 1,000 / 100,000 rows | 107.8 µs / 233.9 µs / 18.26 ms | |
| Snapshot create: empty memtable / right after a write | 347.2 ns / 18.08 ms | the after-write cost was not investigated |
| Snapshot Get, 0 / 100 live snapshots | 77.51 / 80.73 µs | |
| Mixed, 16 workers, 50% / 95% reads | 506.0 / 60.42 µs per op | |
| memtable skiplist Insert / Get / Seek | 907.4 / 451.1 / 517.4 ns | |
| SSTable build (35,000 entries) | 14.84 ms | |
| SSTable Reader.Get hit / miss | 84.17 / 88.10 µs | per-entry reads, finding F5 |
| Bloom MayContain present / absent | 30.08 / 35.25 ns | |
| WAL record marshal, 16 B / 100 B / 1 KiB / 4 KiB | 51.77 ns / 90.89 ns / 368.0 ns / 1.143 µs | |

**Rows above 5% spread.** `full-123413.variance-rerun.micro.txt`
(`-count=20`, same commit, idle machine). Most settled within 5%; four did
not, and the rerun's medians are 5 to 14% above the first run's:

| Benchmark | First run | Rerun (`-count=20`) |
|---|---|---|
| Mixed 50% / 95% reads | 506.0 µs ± 14% / 60.42 µs ± 8% | 534.5 µs ± 4% / 61.87 µs ± 5% |
| WriteBatch 100 / 1000 ops | 936.4 µs ± 7% / 4.035 ms ± 8% | 1.065 ms ± 5% / 4.681 ms ± 9% |
| Snapshot create after write | 18.08 ms ± 11% | 18.00 ms ± 7% |
| SkipListInsert | 907.4 ns ± 14% | 1.026 µs ± 12% |
| RecordMarshal 4 KiB | 1.143 µs ± 7% | 1.288 µs ± 12% |

The ones still above 5% are dominated by fsync latency (WriteBatch 1000,
snapshot after write, which flushes) or by allocation and GC (skiplist
insert, 4 KiB marshal). Treat them as ±10%.

## Phase 2: design experiments

### 2.1 WAL group commit

`bench/results/2026-12-10-bce6a95/phase2/walgc.csv`, 5 s per point, 3
repetitions, medians. "Off" sets `WALOptions.BatchSizeBytes = 1`, which
makes every fsync cover one write. "WAL" drives the WAL writer directly;
"engine" calls `Engine.Put`.

| Writers | WAL, on: writes/s | fsyncs per write | p50 | WAL, off: writes/s | Engine, on: writes/s | fsyncs per write | p50 |
|---|---|---|---|---|---|---|---|
| 1 | 1,189 | 1.0000 | 822 µs | 1,190 | 1,181 | 1.0000 | 824 µs |
| 4 | 2,375 | 0.5000 | 1.65 ms | 1,192 | 1,184 | 1.0000 | 3.31 ms |
| 16 | 9,484 | 0.1250 | 1.65 ms | 1,190 | 1,188 | 1.0000 | 13.2 ms |
| 64 | 37,323 | 0.0312 | 1.67 ms | 1,182 | 1,188 | 1.0000 | 53.0 ms |
| 256 | 153,301 | 0.0074 | 1.66 ms | 1,127 | 1,166 | 1.0000 | 215.1 ms |

Group commit works in the WAL: with N writers each fsync covers about N/2
writes and throughput grows with N. Through the engine it never engages:
`Engine.Put` holds the write path while it waits for its own fsync, so only
one write is ever queued, throughput stays at about 1,180 per second and
latency grows linearly with the number of waiting writers (finding F2).
Turning group commit off makes no difference to the engine. Repetition 3
hit device fsync stalls of 100 ms to 2 s at several points; medians are
reported for that reason.

![WAL group commit throughput](images/benchmarks/walgc-throughput.png)
![WAL group commit fsyncs per write](images/benchmarks/walgc-fsyncs.png)

### 2.2 Bloom filters

`bench/results/2026-12-10-bce6a95/phase2/bloom-*.csv`.

**False-positive rate against theory.** A filter sized for 10,000 keys,
probed 1,000,000 times with absent keys, at different numbers of inserted
keys (`bloom-fpr-synthetic.csv`). Measured rates track
`(1 - e^(-kn/m))^k` at every size and load, for example at 10 bits per key
and the planned load: 0.8808% measured against 0.8436% theory.

![Bloom FPR](images/benchmarks/bloom-fpr.png)

**Filters in real files** (`bloom-fpr-files.csv`). The engine builds each
flushed SSTable's filter for an estimate of 10,000 keys, but a 4 MiB
memtable of 100-byte values holds 29,125 keys. The filter then has 3.43
bits per key and its false-positive rate is 31.6% (median of 14 flushed
files; theory for that load is 31.7%) instead of 0.84%. Compacted files are
built for 100,000 keys and held 15,935, so each spends 62.75 bits per key
(125,000 bytes of filter per file) for a measured false-positive rate of 0
(finding F6).

**Miss latency** (`bloom-miss-latency.csv`), 14 L0 files, 200,000 Gets of
absent keys: filters on, p50 190.7 µs and p99 707.1 µs; filters bypassed,
p50 696.8 µs and p99 1,483.8 µs.

### 2.3 Sparse index (1c667f7)

`bench/results/2026-12-10-efa6c8b/phase2/sparse-index.*`. The same
experiment file was compiled into worktrees at 1c667f7^ (dense index, one
entry per key) and 1c667f7 (sparse index), one table of 35,000 entries, 10
interleaved rounds; `Open` was rerun with 20 rounds of 3 s because its
first spread was above 5%.

| | Dense (1c667f7^) | Sparse (1c667f7) | Change |
|---|---|---|---|
| Index entries | 35,000 | 1,030 | |
| Index block on disk | 910,000 B | 26,780 B | -97.1% |
| File size | 5,258,775 B | 4,375,555 B | -16.8% |
| Heap per open reader | 1,732,549 B | 156,106 B | -91.0% |
| `Open` | 1.303 ms ± 1% | 137.7 µs ± 0% | -89.4% |
| `Open` allocations | 35,013 | 1,056 | -97.0% |
| `Get` (present key) | 6.761 µs ± 5% | 84.07 µs ± 3% | +1,144% |

The sparse index makes tables much cheaper to open and hold, and point
lookups 12 times slower. The lookup cost is not inherent to sparse
indexes: `Reader.Get` walks the entries between two index points with two
`ReadAt` calls each (header, then key) instead of reading the block once,
and there is no block cache (finding F5). That this explains most of the
84 µs is an inference from the code, not a measurement.

### 2.4 Compaction at 10 million keys

`bench/results/2026-12-10-efa6c8b/phase2/compaction.csv`. 10,000,019 keys
of 16 bytes with 100-byte values (1.16 GB of user data) written in a
permuted order in batches, then up to 5 minutes for compaction to settle;
L0 compaction thresholds 2, 4 and 8. Write amplification counts WAL, flush
and compaction bytes over user bytes; read amplification is SSTables probed
per Get over 2,000 sampled Gets of written keys.

| Threshold | Load time | L0 files at end of load | Compactions during load | L0 files after settle | Write amp after settle | Read amp after settle (mean) | Get p50 / p99 after settle | Space amp |
|---|---|---|---|---|---|---|---|---|
| 2 | 60.1 s | 267 | 2 | 131 | 2.81 | 101.0 | 4.45 / 11.20 ms | 1.07 |
| 4 | 71.9 s | 259 | 2 | 133 | 2.84 | 103.2 | 4.53 / 10.97 ms | 1.07 |
| 8 | 237.9 s | 228 | 1 | 228 | 2.41 | 136.6 | 5.27 / 15.90 ms | 1.07 |

None of the runs settled: after 5 minutes L0 still held 131 to 228 files,
far above every threshold, so these are not steady-state amplification
figures. Compaction merges all of L0 with all of L1 into one output (with
the F1 workaround in place). In the 5 minutes of settling, thresholds 2
and 4 each finished one more merge (667 MB and 659 MB written) and
threshold 8 finished none, while the load had produced 1.24 GB of flushed
SSTables in 60 to 238 s. There is no L0 write stall, so L0 grows without
bound and every Get probes it (finding F3). The `read_amp_max` column in
the CSV is capped at 64 by the metrics histogram, not by the engine. At
threshold 8 the sampler recorded nothing between 20 s and 208 s; the gap is
reported as is. After the last sample `Engine.Close` waited more than 9
minutes for an in-flight merge and the process was stopped by hand (noted
in `commands.txt`).

![Compaction write amplification](images/benchmarks/compaction-write-amp.png)
![Compaction read amplification](images/benchmarks/compaction-read-amp.png)
![Compaction space amplification](images/benchmarks/compaction-space-amp.png)

### 2.5 Write stalls

`bench/results/2026-12-10-bce6a95/phase2/stalls.csv`, 2,000,000 keys in
400 batches, 3 repetitions, medians.

| Max immutable memtables | User MB/s | Stall wakeups | Batch p99 | Batch max |
|---|---|---|---|---|
| 1 | 40.59 | 0 | 35.3 ms | 179.3 ms |
| 2 | 40.59 | 0 | 38.5 ms | 158.2 ms |
| 4 | 42.54 | 0 | 40.9 ms | 209.3 ms |

No run stalled. Each run made 65 flushes and 1 compaction, so the
immutable queue never filled; the only stall the engine has is on that
queue, and compaction falling behind never throttles writes (F3).

![Stalls](images/benchmarks/stalls.png)

### 2.6 Recovery

`bench/results/2026-12-10-efa6c8b/phase2/recovery.csv`. A child process
writes until its WAL reaches the target size and is killed with
`TerminateProcess` (no shutdown path); `NewEngine` then replays the WAL and
every key is read back. 3 repetitions, medians.

| WAL size | Replay time | Replay rate | Keys verified |
|---|---|---|---|
| 64 MiB (3 segments) | 0.339 s | 200.1 MB/s | 64,512 of 64,512 |
| 256 MiB (9 segments) | 1.484 s | 181.4 MB/s | 256,032 of 256,032 |
| 1 GiB (33 segments) | 7.718 s | 139.2 MB/s | 1,022,112 of 1,022,112 |

![Recovery](images/benchmarks/recovery.png)

### 2.7 Segment ID collision (finding F1)

`bench/results/2026-12-10-ef9568a/phase2/segids.csv`. 200,000 keys written
in a permuted order in 1,000-key batches, read back while open, closed,
reopened and read back. 3 repetitions per setting.

| `CompactionMaxSSTableSize` | Keys missing while open | Keys missing after reopen | L0/L1 file names shared |
|---|---|---|---|
| 2 MiB (engine default) | 0 | 31,870 (all 3 runs) | 1 |
| 1 TiB (single output file) | 0 | 0 | 0 |

## Phase 3: end to end

Built at 28b05d0; sqlload, PostgreSQL and profiles with the same code
rebuilt at c7823c3 with `-trimpath` (that commit changes scripts only).
`bench/results/2026-12-10-28b05d0/phase3/`. Every point is a single run.

### kvload: loopback gRPC against embedded

`kvload.csv`. 50% reads, uniform keys over 200,000 preloaded keys, 100-byte
values, 10 s.

| Clients | Embedded ops/s | Read p50 / p99 | Write p50 | gRPC ops/s | Read p50 / p99 | Write p50 |
|---|---|---|---|---|---|---|
| 1 | 2,125 | 95.7 / 342.0 µs | 803 µs | 1,609 | 222.7 / 988.2 µs | 836 µs |
| 16 | 2,285 | 91.3 / 298.8 µs | 13.2 ms | 2,161 | 244.6 / 926.2 µs | 13.6 ms |
| 64 | 2,328 | 87.0 / 249.9 µs | 52.7 ms | 2,205 | 235.8 / 1,035.3 µs | 53.8 ms |

The storage service adds 127 to 153 µs to a read's p50 over loopback.
Writes are bound by the engine (F2) either way.

![kvload transport](images/benchmarks/kvload-transport.png)

### YCSB

`ycsb.csv`. 1,000,000 records of 10 fields × 100 bytes, Zipfian request
distribution, workloads run in the order C, B, A, F, E on one loaded
dataset, 10 s per point (shrunk from 15 s). The load phase writes durable
batches of 100 records from 16 threads. Operations per second:

| Store | Load (records/s) | Threads | C | B | A | F | E |
|---|---|---|---|---|---|---|---|
| penguin over gRPC | 61,756 | 1 | 4,554 | 3,650 | 1,478 | 1,858 | 1.5 |
| | | 16 | 43,289 | 21,870 | 2,177 | 3,355 | 3.8 |
| | | 64 | 50,274 | 19,569 | 2,321 | 3,070 | 0.1 |
| penguin embedded | 62,887 | 1 | 26,694 | 13,960 | 2,207 | 3,349 | 2.5 |
| | | 16 | 59,911 | 22,146 | 2,394 | 3,486 | 5.6 |
| | | 64 | 65,509 | 21,215 | 2,131 | 3,247 | 16.6 |
| Pebble, 1 MiB cache | 90,312 | 1 | 39,738 | 15,152 | 2,180 | 3,259 | 3,049 |
| | | 16 | 199,021 | 90,219 | 16,301 | 22,976 | 15,055 |
| | | 64 | 197,835 | 132,383 | 49,973 | 53,672 | 16,152 |
| Pebble, 8 MiB cache (default) | 38,914 | 1 | 34,025 | 15,087 | 1,500 | 3,232 | 1,506 |
| | | 16 | 182,881 | 95,916 | 3,692 | 15,167 | 13,241 |
| | | 64 | 207,494 | 134,355 | 35,017 | 16,208 | 25,292 |

- Update-heavy workloads (A, F) stay near 2,100 to 3,500 ops/s on penguin
  at any thread count (F2); Pebble's group commit takes A from 2,180 to
  49,973 ops/s between 1 and 64 threads.
- Workload E: a penguin scan takes 0.4 to 2.8 s (p50), because the
  engine's `Scan` takes only a prefix and has no seek, so a scan starting
  in the middle of the table reads and skips every key before it (finding
  F7). At 64 threads over gRPC one scan completed in the 10 s window.
- One read in workload B (penguin embedded, 1 thread) returned "not found"
  for a key that had been loaded: 1 of 132,614 reads (finding F8).
- Single runs: write-heavy Pebble points are affected by device fsync
  stalls (for example Pebble default cache, A at 16 threads, update p99
  214 ms), which is why the 8 MiB cache is slower than the 1 MiB cache in
  several write-heavy cells. Do not read cache effects into these cells.

![YCSB 1 thread](images/benchmarks/ycsb-t1.png)
![YCSB 16 threads](images/benchmarks/ycsb-t16.png)
![YCSB 64 threads](images/benchmarks/ycsb-t64.png)

### SQL: penguin gateway and PostgreSQL

`sqlload.csv`, pgx simple protocol, 10 s per point. Tables: `users` 10,000
rows, `users_small` 1,000, `regions` 100, `orders` 10,000 in 20
categories. Workloads: point select by primary key, insert, 100-row range
on the primary key, `GROUP BY category` over `orders`, `users JOIN
regions` for one user. Queries per second (p50):

| Workload | Clients | penguin | PostgreSQL, 128 MB buffers | PostgreSQL, 4 GB buffers |
|---|---|---|---|---|
| point select, 10k rows | 1 | 49.1 (19.3 ms) | 10,550 (87 µs) | 10,777 (88 µs) |
| | 16 | 60.1 (264 ms) | 71,481 (199 µs) | 68,659 (202 µs) |
| point select, 1k rows | 1 | 480.3 (2.04 ms) | 12,048 (76 µs) | 11,326 (82 µs) |
| | 16 | 584.7 (27.4 ms) | 66,100 (211 µs) | 71,935 (206 µs) |
| insert | 1 | 914.5 (1.01 ms) | 1,162 (820 µs) | 1,201 (809 µs) |
| | 4 | 901.7 (3.85 ms) | 2,302 (1.65 ms) | 2,348 (1.66 ms) |
| | 16 | 861.2 (16.0 ms) | 8,893 (1.72 ms) | 9,122 (1.68 ms) |
| range, 100 rows | 1 | 55.4 (17.7 ms) | 7,568 (120 µs) | 8,585 (111 µs) |
| | 16 | 58.8 (263 ms) | 41,996 (311 µs) | 41,299 (321 µs) |
| GROUP BY | 1 | 50.1 (19.6 ms) | 707 (1.34 ms) | 793 (1.24 ms) |
| | 16 | 55.0 (288 ms) | 3,438 (3.77 ms) | 3,413 (3.57 ms) |
| join | 1 | 9.4 (102 ms) | 6,893 (134 µs) | 7,226 (131 µs) |
| | 16 | 19.3 (836 ms) | 39,276 (347 µs) | 42,089 (336 µs) |

The 4-client rows are in the CSV and in the charts. penguin's 16-client
points were also the profiled ones (5 s of CPU profiling at 100 Hz during
the 10 s), so they carry profiler overhead.

Point select time scales with table size (49 q/s on 10,000 rows, 480 q/s
on 1,000) because the executor has no primary-key lookup: every SELECT
scans the whole table from the storage service and filters it in the
gateway, the join is a nested loop over two full scans, and an INSERT
reads its key before writing it to check for duplicates (finding F4).
Inserts at one client run 21% below PostgreSQL, since both pay one flush
per commit; with more clients PostgreSQL's group commit pulls ahead.
The penguin gateway rejects simple-protocol statements without a trailing
`;` (finding F10), so sqlload terminates every statement for both systems.

![SQL 1 connection](images/benchmarks/sqlload-c1.png)
![SQL 16 connections](images/benchmarks/sqlload-c16.png)

### Where the time goes (pprof)

`profiles/*.pprof` (5 s CPU profiles of penguin-gateway and penguin-storage
at 16 connections, one per workload) and `pprof-layers.csv` from
`bench/plot/layers.py`, which assigns each function's flat CPU time to a
layer by package. Shares of each process's samples:

| Workload | Process | Go scheduler and locks | GC and allocation | gRPC and protobuf | Syscalls and network | SQL and pgwire | penguin storage engine |
|---|---|---|---|---|---|---|---|
| point (10k) | gateway | 39.4% | 36.4% | 9.3% | 3.6% | 7.8% | n/a |
| point (10k) | storage | 52.5% | 23.4% | 14.3% | 3.9% | n/a | 1.6% |
| range, 100 rows | storage | 52.1% | 24.4% | 13.9% | 4.2% | n/a | 1.5% |
| join | gateway | 27.3% | 50.8% | 1.5% | 0.4% | 19.3% | n/a |
| insert | gateway | 25.5% | 10.6% | 10.6% | 46.8% | 6.4% | n/a |
| insert | storage | 5.3% | 1.6% | 1.2% | 90.9% | n/a | 0.0% |

For reads, the storage engine itself is under 2% of the storage process:
the time goes into streaming every row of the table over gRPC (scheduler
handoffs, allocation, protobuf) and into allocating and filtering those
rows in the gateway. For inserts, 91% of storage CPU is in syscalls (the
WAL write and fsync). The full table is in `pprof-layers.csv`; profiles
open with `go tool pprof`.

![Gateway CPU by layer](images/benchmarks/layers-gateway.png)
![Storage CPU by layer](images/benchmarks/layers-storage.png)

### PostgreSQL calibration

PostgreSQL is here to calibrate the SQL numbers, not as a like-for-like
competitor: it has indexes, a planner and a buffer pool, and penguin's
gateway has none of those. Both profiles run `fsync=on`,
`synchronous_commit=on` and `wal_sync_method=fsync`; "tuned" only raises
`shared_buffers` from 128 MB to 4 GB, which changes little because the
whole dataset fits in 128 MB.

The first PostgreSQL run used the Windows default `wal_sync_method`,
`open_datasync`, which does not flush the drive's write cache. Its
single-client insert committed in 135 µs (6,707 per second) against 820 µs
with `fsync`, so its writes were not as durable as penguin's. That run is
kept in `sqlload.csv` as `postgres-default-open_datasync` and left out of
the comparison and the charts. This PostgreSQL 18 build does not offer
`fsync_writethrough`.

## Phase 4: head to head

`bench/results/2026-12-10-c2f6769/phase4/kvload.csv`, built at c2f6769.
penguin and Pebble run embedded in the same process behind one KV
interface (`bench/internal/kv`): every write synced, 4 MiB memtable, L0
compaction threshold 4, Bloom filters with 10 bits per key, no compression
for Pebble (penguin compresses nothing), Pebble block cache 1 MiB ("tiny",
closest to penguin, which has no block cache) or 8 MiB (Pebble's default).
200,000 preloaded keys, 100-byte values, uniform keys, 10 s per point, 3
repetitions, medians with the range of the 3 runs.

| Reads | Clients | penguin ops/s | Pebble, 1 MiB cache | Pebble, 8 MiB cache |
|---|---|---|---|---|
| 0% | 1 | 1,128 (1,100 to 1,166) | 1,184 (1,169 to 1,196) | 1,191 (1,170 to 1,195) |
| 0% | 16 | 1,176 (1,165 to 1,178) | 8,500 (7,468 to 9,404) * | 9,159 (8,789 to 9,454) * |
| 50% | 1 | 2,124 (2,120 to 2,191) | 2,358 (488 to 2,367) * | 2,335 (2,307 to 2,367) |
| 50% | 16 | 2,326 (2,297 to 2,329) | 18,032 (14,052 to 18,389) * | 17,790 (17,650 to 18,624) * |
| 95% | 1 | 8,111 (7,342 to 8,509) * | 17,729 (15,789 to 18,450) * | 17,154 (13,700 to 17,390) * |
| 95% | 16 | 13,441 (9,730 to 14,443) * | 120,763 (66,406 to 127,914) * | 113,279 (39,497 to 122,436) * |
| 100% | 1 | 10,760 (10,535 to 11,812) * | 49,562 (49,413 to 53,515) * | 52,216 (50,036 to 53,179) * |
| 100% | 16 | 14,130 (13,962 to 14,323) | 192,082 (186,122 to 194,460) | 188,188 (183,715 to 189,376) |

\* range wider than 5% of the median. The low outliers in write-bearing
cells coincide with write p99 near 100 ms in that run (for example Pebble
8 MiB, 95% reads, 16 clients, run 1: write p99 99.6 ms), the same device
fsync stalls seen in Phase 2; the 3-run median is reported for that
reason. Read-only cells have no fsyncs and vary less.

Median latencies:

| Reads | Clients | penguin read p50 / p99 | Pebble 1 MiB read p50 / p99 | penguin write p50 | Pebble 1 MiB write p50 |
|---|---|---|---|---|---|
| 0% | 1 | | | 825.9 µs | 811.5 µs |
| 0% | 16 | | | 13.09 ms | 1.63 ms |
| 50% | 1 | 95.6 / 358.9 µs | 35.3 / 119.6 µs | 802.8 µs | 790.0 µs |
| 95% | 1 | 81.5 / 307.7 µs | 20.3 / 58.2 µs | 712.7 µs | 661.5 µs |
| 100% | 1 | 83.1 / 335.6 µs | 18.6 / 43.4 µs | | |
| 100% | 16 | 528.9 / 6,078.5 µs | 71.4 / 240.9 µs | | |

- **Writes from one client are the same speed** on both engines: each is
  one fsync, about 0.8 ms on this disk. This says nothing about either
  engine beyond that.
- **Writes from 16 clients:** Pebble commits 8,500 to 9,159 per second,
  7.2 to 7.8 times penguin's 1,176; penguin's write p50 is 13.1 ms against
  Pebble's 1.6 ms (F2).
- **Reads from one client:** penguin's read p50 is 4.5 times Pebble's
  read-only (83.1 against 18.6 µs), 4.0 times at 95% reads and 2.7 times at
  50% reads; every penguin read below the memtable goes to an SSTable with
  per-entry reads and no block cache (F5).
- **Reads from 16 clients:** penguin's read-only throughput rises only
  1.31 times from 1 to 16 clients (10,760 to 14,130) and its read p50 rises
  from 83.1 to 528.9 µs; Pebble's rises 3.6 to 3.9 times. Why penguin's
  reads do not scale was not profiled (finding F11).
- **Cache size:** with 200,000 keys of 100 bytes the working set is about
  23 MB, and the 1 MiB and 8 MiB caches give the same results within run
  to run spread.

![Engines, 1 client](images/benchmarks/engines-c1.png)
![Engines, 16 clients](images/benchmarks/engines-c16.png)

## Findings, ranked by impact

Findings are recorded, not fixed: no engine code was changed.

1. **F1. Acknowledged writes are lost after a restart (segment ID
   collision).** Background compaction reserves one segment ID but names
   every extra output file with the following IDs, which memtable rotation
   can already have assigned to a WAL segment; that segment's flush then
   writes the same `NNNNNN.sst` path. With default options 31,870 of
   200,000 fsynced keys were missing after close and reopen, in 3 of 3
   runs; the first full benchmark run failed with "duplicate FileID found"
   and "data corruption detected". Every write benchmark here runs with
   single-output compaction to avoid it.
2. **F2. Durable write throughput does not scale with concurrency.** The
   WAL's group commit reaches 153,301 durable writes/s at 256 writers, but
   `Engine.Put` waits for its own fsync while holding the write path, so
   the engine stays at about 1,180 writes/s from 1 to 256 writers and p50
   latency grows from 0.82 ms to 215 ms. Pebble and PostgreSQL, also
   fsyncing every commit, reach 9,159 writes/s (Phase 4 median) and 8,893
   inserts/s at 16 clients.
3. **F3. Compaction cannot keep up, and nothing slows writers down.**
   Compaction merges all of L0 with all of L1 in one job. At the end of a
   10M-key load L0 held 228 to 267 files (peak 277), 5 minutes of settling
   left 131 to 228, a Get probed 101 to 142 SSTables on average and Get p50
   was 4.4 to 7.2 ms.
   The engine stalls writers only on the immutable memtable queue, never on
   L0 depth. `Close` waits for the in-flight merge (more than 9 minutes
   observed).
4. **F4. The SQL layer scans whole tables.** Point selects, ranges and
   aggregates read every row of the table from the storage service; joins
   are nested loops over full scans; INSERT reads its key before writing.
   Result: 49 point selects/s on a 10,000-row table (PostgreSQL: 10,550),
   9.4 joins/s, and under 2% of storage CPU spent in the storage engine.
   From the code, the duplicate check and the write are separate
   operations, so two concurrent inserts of one key can both pass the check
   (not tested).
5. **F5. SSTable point reads issue one or two syscalls per entry.**
   `Reader.Get` reads each entry between two sparse-index points with
   separate `ReadAt` calls and has no block cache: 84 µs per SSTable Get
   against 6.8 µs with the old dense index, and a read-only Get p50 4.5
   times Pebble's (Phase 4).
6. **F6. Bloom filters are sized from fixed estimates.** Flush filters
   assume 10,000 keys and get 29,125 (31.6% false positives instead of
   0.84%); compaction filters assume 100,000 and get 15,935 (62.75 bits
   per key, 125 KB per file).
7. **F7. Scan has no seek.** A scan from a key in the middle of the table
   reads every key before it: YCSB E runs at 1.5 to 16.6 ops/s on penguin
   and 1,506 to 25,292 on Pebble.
8. **F8. One read of a loaded key returned "not found".** 1 of 132,614
   reads in YCSB B (penguin embedded, 1 thread, F1 workaround on). Not
   reproduced or investigated.
9. **F9. gRPC adds 127 to 153 µs per read** (kvload p50, loopback),
   and the gRPC path streams scans row by row.
10. **F10. The gateway rejects simple-protocol statements without a
    trailing semicolon**, which PostgreSQL clients do not expect.
11. **F11. Embedded reads barely scale with clients.** Read-only, penguin
    goes from 10,760 to 14,130 ops/s between 1 and 16 clients while its
    read p50 rises from 83 to 529 µs; Pebble scales 3.6 to 3.9 times on
    the same machine. Not profiled.

## Resume claims

Each claim is backed by a file in `bench/results/`. Phrased so they stay
true on their own.

| Claim | Evidence |
|---|---|
| Built a reproducible benchmark suite for a Go LSM storage engine and SQL layer (testing.B with benchstat, HdrHistogram load generators, go-ycsb, pprof), with Pebble and PostgreSQL 18 baselines run at equal durability | `bench/`, `docs/benchmarks.md`, every `commands.txt` |
| Found a data-loss bug with the suite: a segment ID collision between compaction outputs and memtable flushes lost 31,870 of 200,000 fsynced keys after restart, in 3 of 3 runs | `2026-12-10-ef9568a/phase2/segids.csv` |
| Measured WAL group commit cutting fsyncs per write from 1.0 to 0.0074 at 256 concurrent writers (153k durable writes/s against 1.1k without it), and showed the engine's write path serialises above the WAL so it gains none of that | `2026-12-10-bce6a95/phase2/walgc.csv` |
| Quantified a sparse SSTable index change: 89% faster table open (1.30 ms to 138 µs) and 91% less heap per open table, at the cost of 12x slower point lookups, and traced the lookup cost to per-entry reads | `2026-12-10-efa6c8b/phase2/sparse-index.*` |
| Showed with measured false-positive rates that flush-time Bloom filters held 2.9x the keys they were sized for, raising their false-positive rate from a 0.84% design point to 31.6%, and validated the filter against theory within 5% at the design load | `2026-12-10-bce6a95/phase2/bloom-*.csv` |
| Profiled the SQL path and showed under 2% of storage CPU in the storage engine for point queries, with the rest in full-table scans streamed over gRPC | `2026-12-10-28b05d0/phase3/pprof-layers.csv` |

**Rejected claims** (tempting, not supported):

- "Group commit gives 130x write throughput." True for the WAL alone; the
  engine gets none of it (F2).
- "Zero write stalls under load." True in the stall experiment, but only
  because the engine never stalls on L0 depth while L0 grows without bound
  (F3).
- "penguin matches Pebble on single-client writes." The numbers are equal,
  but both are just measuring one fsync per write; that says nothing about
  either engine.
- "PostgreSQL commits an insert in 135 µs." That run did not flush the
  drive cache.
- Any compaction write or read amplification as a steady-state figure:
  no 10M-key run settled.
- Any claim of percentage overhead for gRPC or of SQL speed relative to
  PostgreSQL as an engine property: the SQL gap is the missing index path
  (F4), not the storage engine.

## Not measured

- **Linux, and server hardware.** Everything ran on one Windows laptop. On
  Linux the same scripts run, but no number here comes from Linux.
- **Cold page cache.** Windows has no unprivileged way to drop the standby
  list; every read number is with a warm OS cache.
- **Steady-state compaction amplification.** No 10M-key run reached
  L0 below its threshold within 5 minutes of settling.
- **Memory use (RSS) of any process.**
- **Repetitions for Phase 3.** One run per point; Phases 2 and 4 have 3.
- **The concurrent duplicate-insert race** in F4 (read from code only), and
  the cause of F8.
- **Pebble over gRPC and PostgreSQL under YCSB.** Pebble is only embedded;
  PostgreSQL only runs sqlload.
- **The consensus and Raft packages** (`internal/consensus`): not exercised.
- **Recovery after a crash during compaction**, and recovery time with the
  default (multi-output) compaction, which F1 makes unsafe.
- **The SQL workloads at other table sizes** beyond the 10,000 and 1,000
  rows shown.

## Time budget and what was shrunk

The budget was about 2 hours. The work took longer: the first recorded run
is at 11:02 and the last Phase 4 run finished after 16:00 on 2026-12-10,
including the failed first Phase 1 run, the F1 investigation and reruns
for variance. To stay close to the budget:

- YCSB points run 10 s instead of 15 s, and Phase 3 points are single
  runs.
- Compaction settle time was capped at 5 minutes per threshold, which was
  not enough to settle.
- sqlload uses 10 s per point and 5 s profiles at the highest concurrency
  only.
- Phase 4 uses 10 s per point.

## Charts

All charts are drawn by `bench/plot/plot.py` from the CSVs named above and
committed as PNG and SVG in `docs/images/benchmarks/`.
