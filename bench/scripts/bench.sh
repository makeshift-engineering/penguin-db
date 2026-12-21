#!/usr/bin/env bash
# Runs the penguin-db benchmark suite and saves raw output under
# bench/results/<YYYY-MM-DD>-<short-commit>[-dirty]/.
#
# Usage:
#   bench/scripts/bench.sh quick          one short pass of every microbenchmark plus a kvload smoke run
#   bench/scripts/bench.sh full           microbenchmarks with -count=$BENCH_COUNT (default 10), summarised by benchstat
#   bench/scripts/bench.sh compare BASE   benchstat of BASE against HEAD, each built in its own git worktree
#   bench/scripts/bench.sh experiments    Phase 2 design experiments (WAL group commit, Bloom, stalls, recovery, compaction, sparse index)
#   bench/scripts/bench.sh load           end-to-end kvload, sqlload (penguin, and PostgreSQL if PENGUIN_PG_DSN is set) and YCSB
#   bench/scripts/bench.sh engines        penguin vs Pebble embedded, read ratios 0/0.5/0.95/1 at 1 and 16 clients, BENCH_REPS reps (default 3)
#
# Environment:
#   BENCH_DATA_DIR   where engines write their data (default: system temp dir)
#   BENCH_COUNT      -count for full and compare (default 10)
#   BENCHTIME        -benchtime (default 1s for full and compare, 100ms for quick)
#   BENCH_PKGS       packages to benchmark (default ./internal/storage/...)
#   BENCH_FILTER     -bench regexp (default .)
set -euo pipefail

repo=$(git rev-parse --show-toplevel)
cd "$repo"

mode=${1:-}
count=${BENCH_COUNT:-10}
exe=$(go env GOEXE)
pkgs=${BENCH_PKGS:-./internal/storage/...}
filter=${BENCH_FILTER:-.}

dirty=""
if [ -n "$(git status --porcelain -- . ':(exclude)bench/results')" ]; then
  dirty="-dirty"
fi
results="$repo/bench/results/$(date +%F)-$(git rev-parse --short=7 HEAD)$dirty"
mkdir -p "$results"
tag="$mode-$(date +%H%M%S)"

# Point the Go temp dir (used by testing.B.TempDir and os.MkdirTemp) at
# BENCH_DATA_DIR so every run gets a fresh directory on the chosen disk.
data_dir=${BENCH_DATA_DIR:-}
if [ -n "$data_dir" ]; then
  mkdir -p "$data_dir"
  case "$(uname -s)" in
  MINGW* | MSYS* | CYGWIN*)
    win=$(cygpath -w "$data_dir")
    export TMP="$win" TEMP="$win"
    ;;
  *) export TMPDIR="$data_dir" ;;
  esac
else
  data_dir=$(go env GOTMPDIR)
  [ -n "$data_dir" ] || data_dir=${TMPDIR:-${TMP:-/tmp}}
fi

bash bench/scripts/capture-env.sh "$results/$tag.env.txt" "$data_dir"

# record prints a command to the run's command log, then runs it with output
# appended to the file named by $1.
record() {
  local outfile=$1
  shift
  local cmd="$*"
  printf '%s\n' "${cmd//$repo\//<repo>/}" >>"$results/$tag.commands.txt"
  "$@" 2>&1 | tee -a "$outfile"
}

# build_tools builds the servers (with the pprof endpoint compiled in) and the
# bench load generators into bin/. Data directories come from the Go temp dir
# set above. Pebble uses cgo when a working C compiler is present, as it does
# in normal builds.
build_tools() {
  mkdir -p bin
  # -trimpath keeps local source and module cache paths out of saved profiles.
  go build -trimpath -tags pprof -o bin/penguin-storage$exe ./cmd/storage-node
  go build -trimpath -tags pprof -o bin/penguin-gateway$exe ./cmd/gateway
  for t in experiments kvload sqlload ycsb; do
    (cd bench && go build -trimpath -o ../bin/bench-$t$exe ./cmd/$t)
  done
}

case "$mode" in
quick)
  benchtime=${BENCHTIME:-100ms}
  record "$results/$tag.micro.txt" \
    go test -run '^$' -bench "$filter" -benchmem -count=1 -benchtime="$benchtime" -timeout 30m $pkgs
  # This run only drives penguin, so it is built without cgo. That keeps it
  # working where the cgo toolchain does not, such as Git Bash on Windows.
  (cd bench && record "$results/$tag.kvload.txt" \
    env CGO_ENABLED=0 go run ./cmd/kvload -target embedded -label "$tag" -out "$results/$tag" \
    -duration 3s -concurrency 4 -keys 20000 -read-ratio 0.5 -counters)
  ;;
full)
  benchtime=${BENCHTIME:-1s}
  record "$results/$tag.micro.txt" \
    go test -run '^$' -bench "$filter" -benchmem -count="$count" -benchtime="$benchtime" -timeout 0 $pkgs
  # benchstat prints its input paths in the table header; run it from the
  # results directory so only file names appear.
  (cd "$results" && record "$tag.benchstat.txt" benchstat "$tag.micro.txt")
  ;;
compare)
  base_ref=${2:?usage: bench.sh compare BASE}
  base_sha=$(git rev-parse --verify "$base_ref^{commit}")
  head_sha=$(git rev-parse HEAD)
  if [ -n "$dirty" ]; then
    echo "warning: uncommitted changes are not part of the comparison; HEAD is $head_sha" | tee -a "$results/$tag.notes.txt"
  fi
  benchtime=${BENCHTIME:-1s}
  wt=$(mktemp -d "${TMPDIR:-/tmp}/penguin-compare.XXXXXX")
  cleanup() {
    git worktree remove --force "$wt/base" >/dev/null 2>&1 || true
    git worktree remove --force "$wt/head" >/dev/null 2>&1 || true
    rm -rf "$wt"
  }
  trap cleanup EXIT
  git worktree add --detach "$wt/base" "$base_sha" >/dev/null
  git worktree add --detach "$wt/head" "$head_sha" >/dev/null

  # Older commits may predate the benchmarks. Copy HEAD's benchmark files and
  # their helper package into the base worktree where they are missing, and
  # say so in the notes. If they do not compile against the old code, the
  # comparison stops with the compiler error.
  for f in $(git ls-files '*_bench_test.go' 'internal/benchutil/*'); do
    if [ ! -e "$wt/base/$f" ]; then
      mkdir -p "$(dirname "$wt/base/$f")"
      cp "$f" "$wt/base/$f"
      echo "copied $f from HEAD into base worktree" >>"$results/$tag.notes.txt"
    fi
  done
  {
    echo "base=$base_ref ($base_sha)"
    echo "head=$head_sha"
    echo "runs are interleaved: base then head, $count times, each -count=1"
  } >>"$results/$tag.notes.txt"

  # Interleave base and head runs so slow drift (heat, background load)
  # affects both sides equally.
  for i in $(seq 1 "$count"); do
    echo "== round $i/$count =="
    (cd "$wt/base" && record "$results/$tag.base.txt" \
      go test -run '^$' -bench "$filter" -benchmem -count=1 -benchtime="$benchtime" -timeout 0 $pkgs)
    (cd "$wt/head" && record "$results/$tag.head.txt" \
      go test -run '^$' -bench "$filter" -benchmem -count=1 -benchtime="$benchtime" -timeout 0 $pkgs)
  done
  (cd "$results" && record "$tag.benchstat.txt" benchstat "base=$tag.base.txt" "head=$tag.head.txt")
  ;;
experiments)
  # Phase 2 design experiments; sizes are the ones reported in bench/README.md.
  build_tools
  exp=bin/bench-experiments$exe
  record "$results/$tag.segids.txt" $exp segids -out "$results/$tag"
  record "$results/$tag.walgc.txt" $exp walgc -out "$results/$tag"
  record "$results/$tag.bloom.txt" $exp bloom -out "$results/$tag"
  record "$results/$tag.stalls.txt" $exp stalls -out "$results/$tag"
  record "$results/$tag.recovery.txt" $exp recovery -out "$results/$tag"
  record "$results/$tag.compaction.txt" $exp compaction -out "$results/$tag" ${BENCH_COMPACTION_ARGS:-}
  record "$results/$tag.sparse-index.txt" bash bench/scripts/sparse-index.sh "$results/$tag"
  ;;
load)
  # Phase 3 and 4 end to end. PostgreSQL runs only when PENGUIN_PG_DSN is set.
  build_tools
  for target in embedded grpc; do
    for conc in 1 16 64; do
      record "$results/$tag.kvload.txt" bin/bench-kvload$exe -target $target -concurrency $conc \
        -label "$target-c$conc" -out "$results/$tag" -storage-bin bin/penguin-storage$exe
    done
  done
  record "$results/$tag.sqlload.txt" bin/bench-sqlload$exe -target penguin -out "$results/$tag" \
    -storage-bin bin/penguin-storage$exe -gateway-bin bin/penguin-gateway$exe -profile-seconds 5
  if [ -n "${PENGUIN_PG_DSN:-}" ]; then
    # sqlload reads PENGUIN_PG_DSN itself, so the DSN is not written to commands.txt.
    record "$results/$tag.sqlload.txt" bin/bench-sqlload$exe -target postgres \
      -label "${PENGUIN_PG_LABEL:-postgres}" -out "$results/$tag"
  fi
  record "$results/$tag.ycsb.txt" bin/bench-ycsb$exe -out "$results/$tag" -storage-bin bin/penguin-storage$exe \
    -duration "${BENCH_YCSB_DURATION:-15s}" \
    -stores "${BENCH_YCSB_STORES:-penguin-grpc,penguin,pebble-tinycache,pebble-defaultcache}"
  ;;
engines)
  # Phase 4: penguin and Pebble embedded behind one KV interface, every write
  # synced, BENCH_REPS repetitions of each point.
  build_tools
  for rep in $(seq 1 "${BENCH_REPS:-3}"); do
    for rr in 0 0.5 0.95 1; do
      for conc in 1 16; do
        for target in embedded pebble-tinycache pebble-defaultcache; do
          record "$results/$tag.kvload.txt" bin/bench-kvload$exe -target $target -concurrency $conc \
            -read-ratio $rr -label "$target-r$rr-c$conc-rep$rep" -out "$results/$tag"
        done
      done
    done
  done
  ;;
*)
  sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
  ;;
esac

echo "results saved in $results (run tag $tag)"
