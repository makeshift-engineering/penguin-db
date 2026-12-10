"""Per-layer CPU breakdown of saved pprof profiles.

Each function's flat (self) CPU time is assigned to one layer by its package,
so the layers of one profile add up to 100% of its samples.

Usage: python bench/plot/layers.py PROFILE_DIR OUT_CSV
Needs the go command on PATH (it runs go tool pprof -top).
"""

import csv
import os
import re
import subprocess
import sys

M = "github.com/makeshift-engineering/penguin-db/"

# First match wins. Order matters: specific packages before broad ones.
LAYERS = [
    ("pgwire", [M + "internal/wire"]),
    ("sql parse+plan", [M + "internal/sql/lexer", M + "internal/sql/parser", M + "internal/sql/planner",
                        M + "internal/sql/ast", M + "internal/sql/diagnostic", M + "internal/sql/utils"]),
    ("sql executor", [M + "internal/sql/executor", M + "internal/sql."]),
    ("bridge (kv client, codec, catalog)", [M + "internal/bridge"]),
    ("storage rpc server", [M + "internal/rpc", M + "gen/"]),
    ("storage engine", [M + "internal/storage"]),
    ("grpc + protobuf", ["google.golang.org/grpc", "google.golang.org/protobuf", "golang.org/x/net/http2"]),
    ("go runtime: gc + alloc", ["runtime.gc", "runtime.scan", "runtime.mallocgc", "runtime.tryDeferToSpanScan",
                                "runtime.markBits", "runtime.greyobject", "runtime.findObject", "runtime.sweep",
                                "runtime.(*mspan)", "runtime.(*mheap)", "runtime.(*mcache)", "runtime.(*mcentral)",
                                "runtime.(*gcWork)", "runtime.(*gcBits)", "runtime.memclr", "runtime.wbBuf",
                                "runtime.bulkBarrier", "runtime.heapBits", "runtime.typePointers",
                                "runtime.(*sweepLocked)", "runtime.(*spanSet)", "runtime.makeslice",
                                "runtime.newobject", "runtime.growslice", "runtime.nextFreeFast",
                                "runtime.mallocgcSmall", "runtime.mallocgcTiny", "runtime.mallocgcLarge",
                                "runtime.(*mspan).", "runtime.spanOf", "runtime.pageIndexOf", "runtime.spanClass",
                                "runtime.(*spanScanOwnership)"]),
    ("syscalls + network", ["syscall.", "internal/syscall", "internal/poll", "net.", "runtime.cgocall",
                            "runtime.asmstdcall", "runtime.stdcall", "os."]),
    ("go runtime: scheduler + other", ["runtime.", "runtime/", "sync.", "internal/runtime", "internal/sync"]),
]

LINE = re.compile(r"^\s*([\d.]+)(\w+)\s+[\d.]+%\s+[\d.]+%\s+[\d.]+\w+\s+[\d.]+%\s+(.+)$")
UNIT = {"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "ms": 1e-3, "s": 1.0, "min": 60.0, "h": 3600.0}


def layer_of(fn):
    for name, prefixes in LAYERS:
        for p in prefixes:
            if fn.startswith(p):
                return name
    return "other"


def flat_by_function(path):
    out = subprocess.run(["go", "tool", "pprof", "-top", "-nodecount=1000000", "-nodefraction=0", "-edgefraction=0", path],
                         capture_output=True, text=True, encoding="utf-8", check=True).stdout
    for line in out.splitlines():
        m = LINE.match(line)
        if m:
            yield m.group(3).strip(), float(m.group(1)) * UNIT[m.group(2)]


def main():
    if len(sys.argv) != 3:
        sys.exit("usage: layers.py PROFILE_DIR OUT_CSV")
    src, dst = sys.argv[1], sys.argv[2]
    names = [n for n, _ in LAYERS] + ["other"]
    rows = []
    for f in sorted(os.listdir(src)):
        if not f.endswith(".pprof"):
            continue
        workload, proc, conc = f[: -len(".pprof")].split(".")
        totals = dict.fromkeys(names, 0.0)
        for fn, secs in flat_by_function(os.path.join(src, f)):
            totals[layer_of(fn)] += secs
        total = sum(totals.values())
        for n in names:
            if totals[n] > 0:
                rows.append([workload, proc, conc.lstrip("c"), n, f"{totals[n]:.3f}", f"{100 * totals[n] / total:.1f}"])
    with open(dst, "w", newline="") as fh:
        w = csv.writer(fh, lineterminator="\n")
        w.writerow(["workload", "process", "concurrency", "layer", "cpu_s", "pct_of_process"])
        w.writerows(rows)
    print(f"wrote {dst}: {len(rows)} rows")


if __name__ == "__main__":
    main()
