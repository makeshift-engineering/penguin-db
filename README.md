<div align="center">

<img width="90" height="90" alt="transparent-penguin-logo" src="https://github.com/user-attachments/assets/a959ecb1-9528-4ea6-b80a-45b1eb45ba78" />

# Penguin DB

**A fast, transactional LSM-tree-backed key-value store database node.**

_Exposes operations over gRPC and supports prefix-range scans, write batching, and point-in-time read snapshots._

[![Go Tests](https://github.com/makeshift-engineering/penguin-db/actions/workflows/test.yml/badge.svg)](https://github.com/makeshift-engineering/penguin-db/actions/workflows/test.yml)
[![Lint](https://github.com/makeshift-engineering/penguin-db/actions/workflows/lint.yml/badge.svg)](https://github.com/makeshift-engineering/penguin-db/actions/workflows/lint.yml)
[![Coverage](https://img.shields.io/endpoint?url=https://gist.githubusercontent.com/rahulc0dy/a9ad393a6f535c3e23df0f5a067766aa/raw/coverage-badge.json)](https://github.com/makeshift-engineering/penguin-db/actions/workflows/coverage-report.yml)
[![CodeQL](https://github.com/makeshift-engineering/penguin-db/actions/workflows/github-code-scanning/codeql/badge.svg)](https://github.com/makeshift-engineering/penguin-db/actions/workflows/github-code-scanning/codeql)

</div>

---

## Quick Start

Needs Go and [Buf](https://buf.build/).

```bash
make
```

This builds everything, starts the storage node and the SQL gateway in the background, and opens the CLI. Quitting the CLI stops both servers; the storage node flushes to disk before it exits. Server logs are in `.run/storage.log` and `.run/gateway.log`.

Ports, data directory and starting database can be overridden: `make PG_PORT=6000 STORAGE_PORT=6001 DATA_DIR=/tmp/pdb DB=shop`. To run the pieces in separate terminals, use `make storage`, `make gateway` and `make cli`. `make help` lists all targets.

---

## 1. gRPC Code Generation

The gRPC schemas are defined using Protocol Buffers version 3. We use [Buf](https://buf.build/) to manage, lint, and compile our `.proto` schemas.

### Prerequisites

Make sure you have `buf` installed and available in your shell environment:

```bash
# If installed via Go:
go install github.com/bufbuild/buf/cmd/buf@latest
```

### Steps to Auto-Generate Stubs

Navigate to the `proto/` directory and execute `buf generate`:

```bash
cd proto
buf generate
```

This reads `buf.yaml` and `buf.gen.yaml` inside the `proto/` folder, compiling the schemas and writing the resulting Go files to `gen/go/storage/v1/`.

---

## 2. Running the Storage Server

The database server daemon is located under `cmd/storage-node/main.go`.

### Run with Default Settings

By default, the server starts on port `50051` and writes its database engine files to `./data`:

```bash
go run cmd/storage-node/main.go
```

### Run with a Configuration File

You can supply a JSON configuration file using the `-config` flag:

```bash
go run cmd/storage-node/main.go -config configs/config.json
```

A sample `configs/config.json` looks like this:

```json
{
    "server": {
        "port": 50051,
        "dir": "./data"
    },
    "storage": {
        "memtable": {
            "max_size_bytes": 4194304,
            "max_level": 12,
            "max_imm": 2
        },
        "wal": {
            "segment_size_bytes": 33554432,
            "batch_size_bytes": 4194304,
            "ingest_channel_capacity": 10000
        },
        "flush": {
            "estimated_keys": 10000
        },
        "compaction": {
            "threshold": 4,
            "read_buffer_size": 1048576,
            "estimated_keys": 100000,
            "max_sstable_size": 2097152
        }
    }
}
```

### Run with Flag Overrides

You can override specific parameters via CLI flags at startup. Overrides take precedence over values loaded from the configuration file:

```bash
go run cmd/storage-node/main.go -port 8080 -dir ./db-data
```

### Supported CLI Flags

- `-config`: string - Path to the JSON configuration file (e.g., `configs/config.json`).
- `-port`: int - TCP port to bind the gRPC server onto (defaults to `50051`).
- `-dir`: string - Directory path to locate database storage files (defaults to `./data`).

---

## 3. Graceful Shutdown

To stop the server without risking data corruption, send a `SIGINT` (Ctrl+C) or `SIGTERM` signal. The storage node daemon will intercept it and perform a graceful sequence:

1. Stop accepting new incoming client requests.
2. Complete in-progress read-amplifications and prefix-scans.
3. Dispose of all active snapshots.
4. Flush the current active Memtable skip list to a Level 0 SSTable.
5. Gracefully close open segment log writers and shutdown.

---

## 4. Running the SQL Gateway

The gateway speaks the PostgreSQL wire protocol and executes SQL against a running storage node. It reads the `gateway` section of `configs/config.json` (relative to the working directory), and flags override it:

```bash
go run cmd/gateway/main.go -port 5433 -storage-addr 127.0.0.1:50051
psql "host=127.0.0.1 port=5433 user=penguin sslmode=disable"
```

- `-host`: string - Interface to bind (defaults to `127.0.0.1`). The gateway has **no authentication**: anyone who can reach the port can read and change every database. Bind it to another interface only on a trusted network; the gateway logs a warning when you do.
- `-port` / `-p`: int - pgwire TCP port (defaults to `5433`).
- `-storage-addr`: string - gRPC address of the storage node (defaults to `127.0.0.1:50051`).

Things that differ from PostgreSQL:

- Only the simple query protocol is implemented. Drivers that default to the extended protocol need their simple protocol mode, for example `default_query_exec_mode=simple_protocol` for pgx. Extended protocol messages get SQLSTATE `0A000`, and the session stays usable.
- Databases are selected with `USE <name>;`. The `database` connection parameter is honoured only when that database already exists.
- There are no transactions. A query string with several statements runs them one by one and each commits on its own: when one fails, the statements before it stay applied and the ones after it are not run. PostgreSQL would roll the whole string back.

---

## 5. Integration Tests and PostgreSQL Comparison

The SQL integration tests in `tests/` boot a real storage engine, gRPC storage server and wire server, then talk to them over TCP.

`TestSQLRegression` is a differential test: it loads each fixture in `tests/testdata/sql/` into penguin **and** into a live PostgreSQL server, runs every query on both, and compares the results. No expected output is stored in the repository; PostgreSQL is the oracle.

How the comparison works:

- Rows are compared in order when the query has an `ORDER BY`, and as a multiset otherwise (duplicates count). An `ORDER BY` must be total, so add a unique tiebreaker such as `id` when the sort key can repeat.
- Columns that PostgreSQL reports as numeric are compared by value (`120` matches `120.00`) with a relative tolerance of 1e-12, so formatting differences pass but single precision drift does not. All other columns are compared as exact text, so `'001'` does not match `'1'`.
- SQL `NULL` only matches `NULL`; it never matches the text `'NULL'`.
- When both sides fail, their SQLSTATE codes must match. Fixture statements (DDL and DML) are compared too, including command tags such as `INSERT 0 1`.
- Each fixture gets its own database on the reference, named `penguin_ref_<name>_<run id>` and created with `C` collation. The run id is random per test process, so concurrent runs against one server do not collide. The database is dropped afterwards.

Where the PostgreSQL reference comes from:

| Setting | Behaviour |
| --- | --- |
| `PENGUIN_PG_DSN=postgres://user@host:port/db` | Use an existing server. CI does this with a service container. The role needs `CREATEDB` (or superuser), because each fixture creates and later drops its own database. Use a disposable instance, not a server holding real data. |
| *(unset, Docker available)* | Start a throwaway `postgres:18-alpine` container, removed when the tests finish. Override the image with `PENGUIN_PG_IMAGE`. |
| *(unset, no Docker, or `-short`)* | Queries run on penguin only and are reported as skipped. |
| `PENGUIN_PG_REQUIRED=1` | Fail instead of skipping when no reference is available. |

```bash
# With Docker running, this is all you need:
go test ./tests/ -run TestSQLRegression -v

# Against an existing server:
PENGUIN_PG_DSN=postgres://postgres@localhost:5432/postgres go test ./tests/
```

When penguin's numbers knowingly drift from PostgreSQL on a query (for example `FLOAT` being single precision), set `KnownDiff` on that case in `tests/sql_regression_test.go` with the reason. The case is reported as skipped only while everything else matches and numeric columns agree within a relative tolerance of 1e-6. Any other divergence still fails, such as an error on one side, missing rows, different text or a different command tag. The case also fails as soon as penguin matches exactly, so the entry gets removed.

To add coverage, append a query to a scenario or add a new fixture and scenario. You never write expected output.

---

## 6. Benchmarks

Measured on one Windows laptop with every write fsynced, against Pebble (embedded, same KV interface) and PostgreSQL 18.7 (same SQL):

| | penguin | Pebble | PostgreSQL |
| --- | --- | --- | --- |
| Durable writes/s, 1 client | 1,128 | 1,184 | 1,162 (SQL insert) |
| Durable writes/s, 16 clients | 1,176 | 8,500 | 8,893 (SQL insert) |
| Read-only Get p50, 1 client | 83.1 µs | 18.6 µs | |
| SQL point select, 10k rows, 1 client | 49.1 q/s | | 10,550 q/s |

The suite also found a data-loss bug in compaction (31,870 of 200,000 fsynced keys lost after a restart with default options). All results, the findings behind these gaps, and how to reproduce every number are in [bench/README.md](bench/README.md).

```bash
make bench-quick   # smoke test
make bench         # microbenchmarks with benchstat
make bench-load    # end-to-end load against real processes
```
