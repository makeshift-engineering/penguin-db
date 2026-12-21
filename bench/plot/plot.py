"""Draw the benchmark charts from the CSV results.

Usage: python bench/plot/plot.py <results-dir> <output-dir>

For example: python bench/plot/plot.py bench/results bench/results/charts

Every chart is drawn from a CSV the benchmark tools wrote; nothing is
interpolated or estimated. A chart whose CSV is missing is skipped and
reported. Each chart is saved as PNG and SVG.
"""

import csv
import os
import statistics
import sys
from collections import defaultdict

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

# Categorical slots in fixed order (light mode reference palette).
SERIES = ["#257de0", "#f47230", "#00b894", "#f2a600", "#ee7fac", "#008a17", "#6a4ce2", "#ec4647"]
TEXT = "#191919"
TEXT2 = "#666666"
GRID = "#e6e6e6"

plt.rcParams.update({
    "figure.dpi": 110,
    "savefig.dpi": 160,
    "font.size": 10,
    "axes.edgecolor": GRID,
    "axes.labelcolor": TEXT2,
    "axes.titlecolor": TEXT,
    "axes.titlesize": 11,
    "axes.titleweight": "bold",
    "axes.titlelocation": "left",
    "axes.spines.top": False,
    "axes.spines.right": False,
    "axes.grid": True,
    "axes.axisbelow": True,
    "grid.color": GRID,
    "grid.linewidth": 0.8,
    "xtick.color": TEXT2,
    "ytick.color": TEXT2,
    "legend.frameon": False,
    "lines.linewidth": 2,
    "lines.markersize": 5,
})


STORE_NAMES = {
    "penguin-grpc": "penguin over gRPC",
    "penguin": "penguin embedded",
    "pebble-tinycache": "Pebble, 1 MiB cache",
    "pebble-defaultcache": "Pebble, 8 MiB cache",
}
SQL_NAMES = {
    "penguin": "penguin",
    "postgres-default": "PostgreSQL, 128 MB buffers",
    "postgres-tuned": "PostgreSQL, 4 GB buffers",
}


def find(results, name, under=""):
    """Return the newest file called name under results, or None.

    With under set, only files in a directory of that name are considered.
    """
    hits = []
    for root, _, files in os.walk(results):
        if under and os.path.basename(root) != under:
            continue
        if name in files:
            p = os.path.join(root, name)
            hits.append((os.path.getmtime(p), p))
    return max(hits)[1] if hits else None


def rows(path):
    with open(path, newline="") as f:
        return list(csv.DictReader(f))


def save(fig, out, name, made):
    fig.tight_layout()
    for ext in ("png", "svg"):
        fig.savefig(os.path.join(out, f"{name}.{ext}"), facecolor="white")
    plt.close(fig)
    made.append(name)


def median_by(data, keys, value):
    groups = defaultdict(list)
    for r in data:
        groups[tuple(r[k] for k in keys)].append(float(r[value]))
    return {k: statistics.median(v) for k, v in groups.items()}


def walgc(results, out, made):
    p = find(results, "walgc.csv")
    if not p:
        return "walgc.csv"
    data = rows(p)
    tput = median_by(data, ["layer", "group_commit", "writers"], "writes_per_sec")
    fsy = median_by(data, ["layer", "group_commit", "writers"], "fsyncs_per_write")
    writers = sorted({int(r["writers"]) for r in data})
    lines = [
        ("wal", "true", "WAL alone, group commit on"),
        ("wal", "false", "WAL alone, group commit off"),
        ("engine", "true", "engine Put, group commit on"),
        ("engine", "false", "engine Put, group commit off"),
    ]
    for name, table, ylabel, title in [
        ("walgc-throughput", tput, "durable writes per second (log, median of 3)", "WAL group commit: durable write throughput"),
        ("walgc-fsyncs", fsy, "fsyncs per write (log, median of 3)", "WAL group commit: fsyncs per write"),
    ]:
        fig, ax = plt.subplots(figsize=(7.2, 3.8))
        for i, (layer, gc, label) in enumerate(lines):
            ys = [table.get((layer, gc, str(w))) for w in writers]
            ax.plot(writers, ys, marker="o", color=SERIES[i], label=label,
                    linestyle="-" if gc == "true" else "--")
        ax.set_xscale("log", base=2)
        ax.set_yscale("log")
        ax.set_xticks(writers, [str(w) for w in writers])
        ax.set_xlabel("concurrent writer goroutines")
        ax.set_ylabel(ylabel)
        ax.set_title(title)
        ax.legend(fontsize=8, loc="upper left" if name == "walgc-throughput" else "lower left")
        save(fig, out, name, made)
    return None


def bloom(results, out, made):
    p = find(results, "bloom-fpr-synthetic.csv")
    if not p:
        return "bloom-fpr-synthetic.csv"
    data = rows(p)
    fig, ax = plt.subplots(figsize=(6.4, 3.8))
    bits = sorted({int(r["bits_per_key"]) for r in data})
    for i, b in enumerate(bits):
        d = sorted((r for r in data if int(r["bits_per_key"]) == b), key=lambda r: float(r["load_factor"]))
        # A log axis cannot show zero; points with no false positives are left out.
        meas = [(float(r["load_factor"]), float(r["measured_fpr"])) for r in d if float(r["measured_fpr"]) > 0]
        theo = [(float(r["load_factor"]), float(r["theory_fpr"])) for r in d if float(r["theory_fpr"]) > 0]
        ax.plot([p[0] for p in meas], [p[1] for p in meas], marker="o", color=SERIES[i], label=f"{b} bits/key measured")
        ax.plot([p[0] for p in theo], [p[1] for p in theo], linestyle="--", linewidth=1.2, color=SERIES[i], label=f"{b} bits/key theory")
    ax.set_xscale("log", base=2)
    ax.set_yscale("log")
    ax.set_xlabel("actual keys / estimated keys (filter sized for the estimate)")
    ax.set_ylabel("false-positive rate")
    ax.set_title("Bloom filter false-positive rate vs key overrun")
    ax.text(0.01, 0.97, "1,000,000 probes per point; points with 0 false positives are not drawn", va="top",
            transform=ax.transAxes, fontsize=7, color=TEXT2)
    ax.legend(fontsize=8, ncol=2, loc="lower right")
    save(fig, out, "bloom-fpr", made)
    return None


def compaction(results, out, made):
    p = find(results, "compaction.csv")
    if not p:
        return "compaction.csv"
    data = rows(p)
    thresholds = sorted({int(r["threshold"]) for r in data})
    for name, col, ylabel, title in [
        ("compaction-write-amp", "write_amp", "bytes written / user bytes", "Compaction: write amplification, 10M keys"),
        ("compaction-read-amp", "read_amp_mean", "SSTables probed per Get (mean)", "Compaction: read amplification, 10M keys"),
        ("compaction-space-amp", "space_amp", "bytes on disk / user bytes", "Compaction: space amplification, 10M keys"),
    ]:
        fig, ax = plt.subplots(figsize=(6.4, 3.6))
        for i, t in enumerate(thresholds):
            d = [r for r in data if int(r["threshold"]) == t]
            x = [float(r["elapsed_s"]) for r in d]
            ax.plot(x, [float(r[col]) for r in d], color=SERIES[i], marker="o", label=f"L0 threshold {t}")
        ax.set_xlabel("seconds since load start (load of 10M keys, then up to 5 min settle)")
        ax.set_ylabel(ylabel)
        ax.set_ylim(bottom=0)
        ax.set_title(title)
        ax.legend(loc="lower center", ncol=3, fontsize=8)
        save(fig, out, name, made)
    return None


def stalls(results, out, made):
    p = find(results, "stalls.csv")
    if not p:
        return "stalls.csv"
    data = rows(p)
    imms = sorted({int(r["max_imm"]) for r in data})
    p99 = median_by(data, ["max_imm"], "batch_p99_us")
    mx = median_by(data, ["max_imm"], "batch_max_us")
    fig, ax = plt.subplots(figsize=(6.4, 3.4))
    x = list(range(len(imms)))
    w = 0.38
    b1 = ax.bar([i - w / 2 for i in x], [p99[(str(m),)] / 1e3 for m in imms], w, color=SERIES[0], label="p99")
    b2 = ax.bar([i + w / 2 for i in x], [mx[(str(m),)] / 1e3 for m in imms], w, color=SERIES[1], label="max")
    for bars in (b1, b2):
        ax.bar_label(bars, fmt="%.0f", color=TEXT, fontsize=8, padding=2)
    ax.set_xticks(x, [f"MaxImm {m}" for m in imms])
    ax.set_ylabel("WriteBatch latency, ms (median of reps)")
    ax.set_title("Write stalls: batch latency by immutable memtable limit")
    ax.legend()
    save(fig, out, "stalls", made)
    return None


def recovery(results, out, made):
    p = find(results, "recovery.csv")
    if not p:
        return "recovery.csv"
    data = rows(p)
    med = median_by(data, ["target_bytes"], "replay_s")
    sizes = sorted(med, key=lambda k: int(k[0]))
    fig, ax = plt.subplots(figsize=(6.4, 3.4))
    x = [int(s[0]) / (1 << 20) for s in sizes]
    ys = [med[s] for s in sizes]
    ax.plot(x, ys, marker="o", color=SERIES[0])
    for xi, yi in zip(x, ys):
        ax.annotate(f"{yi:.1f} s", (xi, yi), xytext=(0, 7), textcoords="offset points", ha="center", color=TEXT, fontsize=9)
    ax.set_xlabel("WAL size at kill (MiB)")
    ax.set_ylabel("NewEngine replay time, s (median)")
    ax.set_ylim(bottom=0)
    ax.set_title("Recovery: WAL replay time after kill")
    save(fig, out, "recovery", made)
    return None


def grouped_bars(ax, groups, series, values, log=False):
    n = len(series)
    w = 0.8 / n
    for i, s in enumerate(series):
        xs = [g + (i - (n - 1) / 2) * w for g in range(len(groups))]
        ys = [values.get((s, g), 0) for g in groups]
        bars = ax.bar(xs, ys, w * 0.92, color=SERIES[i], label=s)
        ax.bar_label(bars, labels=[(f"{v:,.1f}" if v < 10 else f"{v:,.0f}") if v else "" for v in ys], fontsize=7, color=TEXT, padding=1, rotation=90)
    ax.set_xticks(range(len(groups)), groups)
    if log:
        ax.set_yscale("log")
    # Headroom above the tallest bar for the rotated value labels and legend.
    lo, hi = ax.get_ylim()
    ax.set_ylim(lo, hi * 12 if log else hi * 1.3)


def ycsb(results, out, made):
    p = find(results, "ycsb.csv")
    if not p:
        return "ycsb.csv"
    data = [r for r in rows(p) if r["workload"] != "load"]
    for threads in sorted({r["threads"] for r in data}, key=int):
        d = [r for r in data if r["threads"] == threads]
        stores = [STORE_NAMES.get(st, st) for st in dict.fromkeys(r["store"] for r in d)]
        wls = list(dict.fromkeys(r["workload"] for r in d))
        vals = {(STORE_NAMES.get(r["store"], r["store"]), r["workload"]): float(r["ops_per_sec"]) for r in d}
        fig, ax = plt.subplots(figsize=(7.2, 3.8))
        grouped_bars(ax, wls, stores, vals, log=True)
        ax.set_xticklabels([f"YCSB {w.upper()}" for w in wls])
        ax.set_ylabel("operations per second (log scale)")
        ax.set_title(f"YCSB, 1M records, Zipfian, {threads} thread{'s' if threads != '1' else ''}")
        ax.legend(fontsize=8, ncol=2, loc="upper right")
        save(fig, out, f"ycsb-t{threads}", made)
    return None


def sqlload(results, out, made):
    p = find(results, "sqlload.csv")
    if not p:
        return "sqlload.csv"
    # The open_datasync run does not flush the drive cache, so its writes are
    # not as durable as penguin's; it is reported in the text only.
    data = [r for r in rows(p) if "open_datasync" not in r["label"]]
    for conc in sorted({r["concurrency"] for r in data}, key=int):
        d = [r for r in data if r["concurrency"] == conc]
        labels = [SQL_NAMES.get(lb, lb) for lb in dict.fromkeys(r["label"] for r in d)]
        wls = list(dict.fromkeys(r["workload"] for r in d))
        vals = {(SQL_NAMES.get(r["label"], r["label"]), r["workload"]): float(r["qps"]) for r in d}
        fig, ax = plt.subplots(figsize=(7.2, 3.8))
        grouped_bars(ax, wls, labels, vals, log=True)
        ax.set_ylabel("queries per second (log scale)")
        ax.set_title(f"SQL workloads, {conc} connection{'s' if conc != '1' else ''}, writes fsynced")
        ax.legend(fontsize=8, ncol=3, loc="upper right")
        save(fig, out, f"sqlload-c{conc}", made)
    return None


def kvload_transport(results, out, made):
    p = find(results, "kvload.csv", under="phase3")
    if not p:
        return "phase3/kvload.csv"
    data = rows(p)
    concs = sorted({r["concurrency"] for r in data}, key=int)
    fig, ax = plt.subplots(figsize=(6.4, 3.6))
    vals = {}
    for r in data:
        vals[("embedded, read p50" if r["target"] == "embedded" else "gRPC, read p50", r["concurrency"])] = float(r["read_p50_us"])
        vals[("embedded, read p99" if r["target"] == "embedded" else "gRPC, read p99", r["concurrency"])] = float(r["read_p99_us"])
    grouped_bars(ax, concs, ["embedded, read p50", "gRPC, read p50", "embedded, read p99", "gRPC, read p99"], vals)
    ax.set_xticklabels([f"{c} client{'s' if c != '1' else ''}" for c in concs])
    ax.set_ylabel("Get latency, microseconds")
    ax.set_title("penguin reads: embedded vs loopback gRPC")
    ax.legend(fontsize=8, ncol=2, loc="upper left")
    save(fig, out, "kvload-transport", made)
    return None


def kvload_engines(results, out, made):
    p = find(results, "kvload.csv", under="phase4")
    if not p:
        return "phase4/kvload.csv"
    data = rows(p)
    for r in data:
        r["rr"] = str(float(r["read_ratio"]))
    med = median_by(data, ["target", "rr", "concurrency"], "ops_per_sec")
    targets = ["embedded", "pebble-tinycache", "pebble-defaultcache"]
    names = {"embedded": "penguin", "pebble-tinycache": "Pebble, 1 MiB cache", "pebble-defaultcache": "Pebble, 8 MiB cache (default)"}
    ratios = sorted({r["rr"] for r in data}, key=float)
    for conc in sorted({r["concurrency"] for r in data}, key=int):
        vals = {(names[t], rr): med[(t, rr, conc)] for t in targets for rr in ratios if (t, rr, conc) in med}
        fig, ax = plt.subplots(figsize=(7.2, 3.8))
        grouped_bars(ax, ratios, [names[t] for t in targets], vals, log=True)
        ax.set_xticklabels([f"{float(rr):.0%} reads" for rr in ratios])
        ax.set_ylabel("operations per second (log, median of 3)")
        ax.set_title(f"Embedded engines, every write synced, {conc} client{'s' if conc != '1' else ''}")
        ax.legend(fontsize=8, ncol=3, loc="upper left")
        save(fig, out, f"engines-c{conc}", made)
    return None


LAYER_GROUPS = [
    ("Go scheduler and locks", ["go runtime: scheduler + other"]),
    ("Go GC and allocation", ["go runtime: gc + alloc"]),
    ("gRPC and protobuf", ["grpc + protobuf"]),
    ("syscalls and network", ["syscalls + network"]),
    ("SQL and pgwire", ["sql parse+plan", "sql executor", "pgwire"]),
    ("penguin storage, rpc, bridge", ["storage engine", "storage rpc server", "bridge (kv client, codec, catalog)"]),
    ("other", ["other"]),
]


def layers(results, out, made):
    p = find(results, "pprof-layers.csv")
    if not p:
        return "pprof-layers.csv"
    data = rows(p)
    group_of = {layer: g for g, ls in LAYER_GROUPS for layer in ls}
    for proc in ("gateway", "storage"):
        d = [r for r in data if r["process"] == proc]
        wls = list(dict.fromkeys(r["workload"] for r in d))
        share = defaultdict(float)
        for r in d:
            share[(r["workload"], group_of.get(r["layer"], "other"))] += float(r["pct_of_process"])
        fig, ax = plt.subplots(figsize=(7.2, 3.4))
        left = [0.0] * len(wls)
        for i, (g, _) in enumerate(LAYER_GROUPS):
            ws = [share[(w, g)] for w in wls]
            if not any(ws):
                continue
            ax.barh(range(len(wls)), ws, left=left, color=SERIES[i], label=g, edgecolor="white", linewidth=1)
            left = [a + b for a, b in zip(left, ws)]
        ax.set_yticks(range(len(wls)), wls)
        ax.invert_yaxis()
        ax.set_xlim(0, 100)
        ax.set_xlabel(f"share of penguin-{proc} CPU samples, % (16 connections)")
        ax.set_title(f"Where penguin-{proc} spends CPU, by layer")
        ax.grid(axis="y", visible=False)
        ax.legend(fontsize=7, ncol=4, loc="upper center", bbox_to_anchor=(0.5, -0.22))
        save(fig, out, f"layers-{proc}", made)
    return None


def main():
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    results, out = sys.argv[1], sys.argv[2]
    os.makedirs(out, exist_ok=True)
    made, missing = [], []
    for fn in (walgc, bloom, compaction, stalls, recovery, ycsb, sqlload, kvload_transport, kvload_engines, layers):
        m = fn(results, out, made)
        if m:
            missing.append(m)
    print("charts:", ", ".join(made) or "none")
    if missing:
        print("skipped, CSV not found:", ", ".join(missing))


if __name__ == "__main__":
    main()
