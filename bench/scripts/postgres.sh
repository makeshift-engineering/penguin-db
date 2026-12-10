#!/usr/bin/env bash
# Start or stop a throwaway PostgreSQL cluster for the sqlload baseline.
#
#   PG_HOME=/path/to/pgsql bench/scripts/postgres.sh start default|tuned [data-dir] [port]
#   PG_HOME=/path/to/pgsql bench/scripts/postgres.sh stop [data-dir]
#
# PG_HOME is a PostgreSQL install (bin/initdb, bin/pg_ctl). The cluster is
# created fresh on every start. Both profiles run with fsync=on and
# synchronous_commit=on, so every committed write is flushed, as in penguin.
#   default: shared_buffers left at the initdb default (128MB)
#   tuned:   shared_buffers=4GB (a quarter of this machine's 16 GB)
# On Windows the WAL sync method is fsync, which calls FlushFileBuffers as
# penguin's fsync does (PostgreSQL 18 builds may not offer
# fsync_writethrough); the platform default,
# open_datasync, writes through without flushing the drive's cache, so its
# commits are not equally durable. Set PG_WAL_SYNC_METHOD to override.
# Nothing else is changed. On success the DSN is printed for PENGUIN_PG_DSN.
set -euo pipefail

: "${PG_HOME:?set PG_HOME to a PostgreSQL install}"
bin="$PG_HOME/bin"
cmd="${1:?start or stop}"

case "$cmd" in
start)
    profile="${2:?default or tuned}"
    data="${3:-${TMPDIR:-/tmp}/penguin-bench-pg}"
    port="${4:-55432}"
    case "$profile" in
    default) extra="" ;;
    tuned) extra="-c shared_buffers=4GB" ;;
    *) echo "unknown profile $profile" >&2; exit 2 ;;
    esac
    sync=""
    case "$(uname -s)" in
    MINGW* | MSYS* | CYGWIN*) sync="-c wal_sync_method=${PG_WAL_SYNC_METHOD:-fsync}" ;;
    *) [ -n "${PG_WAL_SYNC_METHOD:-}" ] && sync="-c wal_sync_method=$PG_WAL_SYNC_METHOD" ;;
    esac
    "$bin/pg_ctl" -D "$data" stop -m fast >/dev/null 2>&1 || true
    rm -rf "$data"
    "$bin/initdb" -D "$data" -U postgres -A trust -E UTF8 --no-locale >/dev/null
    "$bin/pg_ctl" -D "$data" -l "$data/server.log" -w start \
        -o "-p $port -c listen_addresses=127.0.0.1 -c fsync=on -c synchronous_commit=on $sync $extra" >/dev/null
    "$bin/psql" -h 127.0.0.1 -p "$port" -U postgres -d postgres -Atc \
        "SELECT name || '=' || current_setting(name) FROM pg_settings WHERE name IN ('server_version','fsync','synchronous_commit','shared_buffers','wal_sync_method','full_page_writes') ORDER BY name" >&2
    echo "postgres://postgres@127.0.0.1:$port/postgres?sslmode=disable"
    ;;
stop)
    data="${2:-${TMPDIR:-/tmp}/penguin-bench-pg}"
    "$bin/pg_ctl" -D "$data" stop -m fast
    ;;
*)
    echo "usage: postgres.sh start default|tuned [data-dir] [port] | stop [data-dir]" >&2
    exit 2
    ;;
esac
