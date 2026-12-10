#!/usr/bin/env bash
# Phase 2.3: dense index (1c667f7^) against sparse index (1c667f7).
# Builds each commit in its own git worktree, copies the same experiment file
# into both, and runs the size report plus interleaved benchmarks.
#
# Usage: bench/scripts/sparse-index.sh RESULTS_DIR
#   BENCH_COUNT (default 10) rounds; each round runs dense then sparse.
set -euo pipefail

repo=$(git rev-parse --show-toplevel)
cd "$repo"
out=${1:?usage: sparse-index.sh RESULTS_DIR}
mkdir -p "$out"
count=${BENCH_COUNT:-10}
exp=bench/experiments/sparseindex/sparseindex_exp_test.go

wt=$(mktemp -d "${TMPDIR:-/tmp}/penguin-sparse.XXXXXX")
cleanup() {
  git worktree remove --force "$wt/dense" >/dev/null 2>&1 || true
  git worktree remove --force "$wt/sparse" >/dev/null 2>&1 || true
  rm -rf "$wt"
}
trap cleanup EXIT

dense_sha=$(git rev-parse 1c667f7^)
sparse_sha=$(git rev-parse 1c667f7)
git worktree add --detach "$wt/dense" "$dense_sha" >/dev/null
git worktree add --detach "$wt/sparse" "$sparse_sha" >/dev/null
for side in dense sparse; do
  cp "$exp" "$wt/$side/internal/storage/sstable/"
done

{
  echo "dense=1c667f7^ ($dense_sha)"
  echo "sparse=1c667f7 ($sparse_sha)"
  echo "experiment file: $exp (identical in both worktrees)"
  echo "rounds=$count, interleaved dense then sparse, -count=1 -benchtime=1s each"
} >"$out/sparse-index.notes.txt"

for side in dense sparse; do
  (cd "$wt/$side" && go test -tags sparseindexexp -run TestSparseIndexReport -count=1 -v ./internal/storage/sstable/) \
    | grep -E '^[a-z_]+=' >"$out/sparse-index.$side.report.txt"
  echo "== $side ==" && cat "$out/sparse-index.$side.report.txt"
done

: >"$out/sparse-index.dense.bench.txt"
: >"$out/sparse-index.sparse.bench.txt"
for i in $(seq 1 "$count"); do
  echo "round $i/$count"
  for side in dense sparse; do
    (cd "$wt/$side" && go test -tags sparseindexexp -run '^$' -bench 'SparseIndex' -benchmem -count=1 -benchtime=1s ./internal/storage/sstable/) \
      >>"$out/sparse-index.$side.bench.txt"
  done
done
benchstat "dense=$out/sparse-index.dense.bench.txt" "sparse=$out/sparse-index.sparse.bench.txt" | tee "$out/sparse-index.benchstat.txt"
