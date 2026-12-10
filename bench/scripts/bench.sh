#!/usr/bin/env bash
# Runs the penguin-db benchmark suite and saves raw output under
# bench/results/<YYYY-MM-DD>-<short-commit>[-dirty]/.
#
# Usage:
#   bench/scripts/bench.sh quick          one short pass of every microbenchmark plus an engineload smoke run
#   bench/scripts/bench.sh full           microbenchmarks with -count=$BENCH_COUNT (default 10), summarised by benchstat
#   bench/scripts/bench.sh compare BASE   benchstat of BASE against HEAD, each built in its own git worktree
#   bench/scripts/bench.sh load           end-to-end load (added in Phase 3)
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
pkgs=${BENCH_PKGS:-./internal/storage/...}
filter=${BENCH_FILTER:-.}

dirty=""
if [ -n "$(git status --porcelain)" ]; then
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
  printf '%s\n' "$*" >>"$results/$tag.commands.txt"
  "$@" 2>&1 | tee -a "$outfile"
}

case "$mode" in
quick)
  benchtime=${BENCHTIME:-100ms}
  record "$results/$tag.micro.txt" \
    go test -run '^$' -bench "$filter" -benchmem -count=1 -benchtime="$benchtime" -timeout 30m $pkgs
  (cd bench && record "$results/$tag.engineload.txt" \
    go run ./cmd/engineload -label "$tag.engineload" -out "$results" \
    -ops 4000 -concurrency 4 -preload 20000 -read-ratio 0.5 -value-size 100)
  ;;
full)
  benchtime=${BENCHTIME:-1s}
  record "$results/$tag.micro.txt" \
    go test -run '^$' -bench "$filter" -benchmem -count="$count" -benchtime="$benchtime" -timeout 0 $pkgs
  record "$results/$tag.benchstat.txt" benchstat "$results/$tag.micro.txt"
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
  record "$results/$tag.benchstat.txt" benchstat "base=$results/$tag.base.txt" "head=$results/$tag.head.txt"
  ;;
load)
  echo "bench-load: end-to-end load generators are added in Phase 3" >&2
  exit 2
  ;;
*)
  sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
  ;;
esac

echo "results saved in $results (run tag $tag)"
