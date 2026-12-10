"""Draw the charts in docs/benchmarks.md from the CSV results.

Usage: python bench/plot/plot.py <results-dir> <output-dir>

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


def find(results, name):
    """Return the newest file called name under results, or None."""
    hits = []
    for root, _, files in os.walk(results):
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
    data = [r for r in rows(p) if r["layer"] == "engine"]
    tput = median_by(data, ["group_commit", "writers"], "writes_per_sec")
    fsy = median_by(data, ["group_commit", "writers"], "fsyncs_per_write")
    writers = sorted({int(r["writers"]) for r in data})
    for name, table, ylabel, title in [
        ("walgc-throughput", tput, "durable writes per second (median of reps)", "WAL group commit: engine Put throughput"),
        ("walgc-fsyncs", fsy, "WAL fsyncs per write (median of reps)", "WAL group commit: fsyncs per write"),
    ]:
        fig, ax = plt.subplots(figsize=(6.4, 3.6))
        for i, (gc, label) in enumerate([("true", "group commit on (default)"), ("false", "batch size 1 byte (forced off)")]):
            ys = [table.get((gc, str(w))) for w in writers]
            ax.plot(writers, ys, marker="o", color=SERIES[i], label=label)
            ax.annotate(label, (writers[-1], ys[-1]), xytext=(6, 0), textcoords="offset points",
                        color=TEXT, va="center", fontsize=9)
        ax.set_xscale("log", base=2)
        ax.set_xticks(writers, [str(w) for w in writers])
        ax.set_xlabel("concurrent writer goroutines")
        ax.set_ylabel(ylabel)
        ax.set_ylim(bottom=0)
        ax.set_title(title)
        ax.legend(loc="upper left")
        ax.set_xlim(writers[0] / 1.3, writers[-1] * 6)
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
        x = [float(r["load_factor"]) for r in d]
        ax.plot(x, [max(float(r["measured_fpr"]), 1e-7) for r in d], marker="o", color=SERIES[i], label=f"{b} bits/key measured")
        ax.plot(x, [float(r["theory_fpr"]) for r in d], linestyle="--", linewidth=1.2, color=SERIES[i], label=f"{b} bits/key theory")
    ax.set_xscale("log", base=2)
    ax.set_yscale("log")
    ax.set_xlabel("actual keys / estimated keys (filter sized for the estimate)")
    ax.set_ylabel("false-positive rate")
    ax.set_title("Bloom filter false-positive rate vs key overrun")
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
        ("compaction-write-amp", "write_amp", "write amplification (bytes written / user bytes)", "Write amplification while loading"),
        ("compaction-read-amp", "read_amp_mean", "SSTables probed per Get (mean)", "Read amplification while loading"),
        ("compaction-space-amp", "space_amp", "space amplification (bytes on disk / user bytes)", "Space amplification while loading"),
    ]:
        fig, ax = plt.subplots(figsize=(6.4, 3.6))
        for i, t in enumerate(thresholds):
            d = [r for r in data if int(r["threshold"]) == t and r["phase"] == "load"]
            x = [int(r["keys_written"]) / 1e6 for r in d]
            ax.plot(x, [float(r[col]) for r in d], color=SERIES[i], label=f"threshold {t}")
            if x:
                ax.annotate(f"threshold {t}", (x[-1], float(d[-1][col])), xytext=(6, 0), textcoords="offset points",
                            color=TEXT, va="center", fontsize=9)
        ax.set_xlabel("keys written (millions)")
        ax.set_ylabel(ylabel)
        ax.set_ylim(bottom=0)
        ax.set_title(title)
        ax.legend(loc="upper left")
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
        ax.bar_label(bars, labels=[f"{v:,.0f}" if v else "" for v in ys], fontsize=7, color=TEXT, padding=1, rotation=90)
    ax.set_xticks(range(len(groups)), groups)
    if log:
        ax.set_yscale("log")


def ycsb(results, out, made):
    p = find(results, "ycsb.csv")
    if not p:
        return "ycsb.csv"
    data = [r for r in rows(p) if r["workload"] != "load"]
    for threads in sorted({r["threads"] for r in data}, key=int):
        d = [r for r in data if r["threads"] == threads]
        stores = list(dict.fromkeys(r["store"] for r in d))
        wls = list(dict.fromkeys(r["workload"] for r in d))
        vals = {(r["store"], r["workload"]): float(r["ops_per_sec"]) for r in d}
        fig, ax = plt.subplots(figsize=(7.2, 3.8))
        grouped_bars(ax, wls, stores, vals, log=True)
        ax.set_xticklabels([f"YCSB {w.upper()}" for w in wls])
        ax.set_ylabel("operations per second (log scale)")
        ax.set_title(f"YCSB, 1M records, zipfian, {threads} threads")
        ax.legend(fontsize=8, ncol=2, loc="upper right")
        save(fig, out, f"ycsb-t{threads}", made)
    return None


def sqlload(results, out, made):
    p = find(results, "sqlload.csv")
    if not p:
        return "sqlload.csv"
    data = rows(p)
    for conc in sorted({r["concurrency"] for r in data}, key=int):
        d = [r for r in data if r["concurrency"] == conc]
        labels = list(dict.fromkeys(r["label"] for r in d))
        wls = list(dict.fromkeys(r["workload"] for r in d))
        vals = {(r["label"], r["workload"]): float(r["qps"]) for r in d}
        fig, ax = plt.subplots(figsize=(7.2, 3.8))
        grouped_bars(ax, wls, labels, vals, log=True)
        ax.set_ylabel("queries per second (log scale)")
        ax.set_title(f"SQL workloads, simple protocol, {conc} connections")
        ax.legend(fontsize=8, loc="upper right")
        save(fig, out, f"sqlload-c{conc}", made)
    return None


def main():
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    results, out = sys.argv[1], sys.argv[2]
    os.makedirs(out, exist_ok=True)
    made, missing = [], []
    for fn in (walgc, bloom, compaction, stalls, recovery, ycsb, sqlload):
        m = fn(results, out, made)
        if m:
            missing.append(m)
    print("charts:", ", ".join(made) or "none")
    if missing:
        print("skipped, CSV not found:", ", ".join(missing))


if __name__ == "__main__":
    main()
