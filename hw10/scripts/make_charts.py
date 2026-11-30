#!/usr/bin/env python3
"""Charts and tables from results/*.csv.gz and results/summary.jsonl.

usage: .venv/bin/python scripts/make_charts.py [results_dir] [chart_prefix] [where]
  e.g. scripts/make_charts.py results-aws aws- "AWS"
writes charts/<prefix>*.png and <results_dir>/summary-table.md
"""
import csv
import gzip
import json
import pathlib
import sys

import matplotlib

matplotlib.use("Agg")
import matplotlib.lines  # noqa: E402
import matplotlib.pyplot as plt  # noqa: E402
import numpy as np  # noqa: E402

ROOT = pathlib.Path(__file__).resolve().parent.parent
RES = ROOT / (sys.argv[1] if len(sys.argv) > 1 else "results")
PREFIX = sys.argv[2] if len(sys.argv) > 2 else ""
WHERE = sys.argv[3] if len(sys.argv) > 3 else ""
OUT = ROOT / "charts"
OUT.mkdir(exist_ok=True)

DBS = [  # (label prefix, legend name, color) - fixed categorical order
    ("lf-W5R1", "LF W=5 R=1", "#257de0"),
    ("lf-W1R5", "LF W=1 R=5", "#f47230"),
    ("lf-W3R3", "LF W=3 R=3", "#00b894"),
    ("ll-W5R1", "Leaderless W=5 R=1", "#f2a600"),
]
RATIOS = [("w01", "1% writes / 99% reads"), ("w10", "10% / 90%"), ("w50", "50% / 50%"), ("w90", "90% / 10%")]
TEXT, GRID = "#191919", "#e6e6e6"

plt.rcParams.update({
    "font.family": "Helvetica Neue", "font.size": 9, "axes.edgecolor": "#999999", "axes.labelcolor": TEXT,
    "xtick.color": "#666666", "ytick.color": "#666666", "axes.grid": True, "grid.color": GRID,
    "grid.linewidth": 0.6, "axes.spines.top": False, "axes.spines.right": False, "legend.frameon": False,
})


def load(label):
    p = RES / f"{label}.csv.gz"
    if not p.exists():
        return None
    rows = {"read": [], "write": [], "gap": []}
    with gzip.open(p, "rt") as f:
        for r in csv.DictReader(f):
            ok = (r["op"] == "write" and r["status"] == "201") or (r["op"] == "read" and r["status"] in ("200", "404"))
            if not ok:
                continue
            rows[r["op"]].append(float(r["latency_ms"]))
            if r["op"] == "read" and float(r["gap_ms"]) >= 0:
                rows["gap"].append(float(r["gap_ms"]))
    return {k: np.array(v) for k, v in rows.items()}


def hist(ax, data, color, name, bins):
    if len(data) == 0:
        return
    w = np.ones_like(data) * 100.0 / len(data)
    ax.hist(data, bins=bins, weights=w, histtype="step", linewidth=2, color=color, label=name)


def ccdf(ax, data, color, name):
    if len(data) == 0:
        return
    x = np.sort(data)
    y = 1.0 - np.arange(len(x)) / len(x)
    ax.plot(x, y * 100, color=color, linewidth=2, label=name)


def per_ratio_figure(ratio, title, data):
    fig, axes = plt.subplots(2, 3, figsize=(11, 6.2))
    lat_bins = np.logspace(np.log10(0.2), np.log10(5000), 70)
    gap_bins = np.logspace(np.log10(0.5), np.log10(120000), 70)
    for prefix, name, color in DBS:
        d = data.get(prefix)
        if d is None:
            continue
        hist(axes[0, 0], d["read"], color, name, lat_bins)
        hist(axes[0, 1], d["write"], color, name, lat_bins)
        hist(axes[0, 2], d["gap"], color, name, gap_bins)
        ccdf(axes[1, 0], d["read"], color, name)
        ccdf(axes[1, 1], d["write"], color, name)
        if len(d["gap"]):
            x = np.sort(d["gap"])
            axes[1, 2].plot(x, np.arange(1, len(x) + 1) / len(x) * 100, color=color, linewidth=2, label=name)
    for ax, t in zip(axes[0], ["Read latency", "Write latency", "Read-after-write gap (same key)"]):
        ax.set_title(t, fontsize=10, color=TEXT, loc="left")
        ax.set_xscale("log")
        ax.set_ylabel("% of requests")
    for ax in axes[1, :2]:
        ax.set_xscale("log")
        ax.set_yscale("log")
        ax.set_ylabel("% of requests slower than x (log)")
        ax.set_ylim(0.005, 120)
    axes[1, 0].set_title("Read latency tail (CCDF)", fontsize=10, color=TEXT, loc="left")
    axes[1, 1].set_title("Write latency tail (CCDF)", fontsize=10, color=TEXT, loc="left")
    axes[1, 2].set_title("Read-after-write gap (CDF)", fontsize=10, color=TEXT, loc="left")
    axes[1, 2].set_xscale("log")
    axes[1, 2].set_ylabel("% of reads with gap <= x")
    axes[1, 2].axvspan(0, 1200, color="#cccccc", alpha=0.25, lw=0)
    axes[1, 2].text(1.0, 95, "shaded: inside the 1.2 s\nreplication window", fontsize=7.5, color="#666666", va="top")
    for ax in axes[1]:
        ax.set_xlabel("milliseconds (log)")
    for ax in axes[0]:
        ax.set_xlabel("milliseconds (log)")
    for ax in [axes[0, 0], axes[0, 1], axes[1, 0], axes[1, 1]]:
        ax.set_xlim(0.2, 6000)
    for ax in [axes[0, 2], axes[1, 2]]:
        ax.set_xlim(0.5, 150000)
    handles = [matplotlib.lines.Line2D([], [], color=c, lw=2) for _, _, c in DBS]
    fig.legend(handles, [n for _, n, _ in DBS], ncol=4, fontsize=8.5, loc="upper right", bbox_to_anchor=(0.995, 0.995))
    fig.suptitle(f"{WHERE + ': ' if WHERE else ''}Latency and read-after-write gap - {title}", fontsize=11.5, color=TEXT, x=0.01, ha="left")
    fig.tight_layout(rect=(0, 0, 1, 0.97))
    fig.savefig(OUT / f"{PREFIX}latency-{ratio}.png", dpi=170)
    plt.close(fig)


def summaries():
    out = {}
    p = RES / "summary.jsonl"
    for line in p.read_text().splitlines():
        s = json.loads(line)
        out[s["label"]] = s
    return out


def stale_chart(S):
    fig, ax = plt.subplots(figsize=(8, 3.4))
    x = np.arange(len(RATIOS))
    width = 0.2
    for i, (prefix, name, color) in enumerate(DBS):
        vals = []
        for r, _ in RATIOS:
            s = S.get(f"{prefix}-{r}")
            vals.append(100.0 * s["stale_reads"] / max(1, s["read"]["Count"]) if s else 0)
        bars = ax.bar(x + (i - 1.5) * width, vals, width - 0.02, color=color, label=name)
        for b, v in zip(bars, vals):
            ax.text(b.get_x() + b.get_width() / 2, b.get_height() + 0.4, f"{v:.1f}", ha="center", fontsize=7, color=TEXT)
    ax.set_xticks(x, [t for _, t in RATIOS])
    ax.set_ylabel("stale reads, % of all reads")
    ax.set_title(f"{WHERE + ': ' if WHERE else ''}Stale reads (older than a version the client had already seen)", fontsize=10, loc="left", color=TEXT)
    ax.legend(fontsize=7.5, ncol=4, loc="upper left")
    ax.set_ylim(0, max(5, ax.get_ylim()[1] * 1.15))
    fig.tight_layout()
    fig.savefig(OUT / f"{PREFIX}stale-reads.png", dpi=170)
    plt.close(fig)


def pct_chart(S, op, fname, title):
    fig, axes = plt.subplots(1, 2, figsize=(9, 3.2), sharey=False)
    x = np.arange(len(RATIOS))
    width = 0.2
    for ax, q in zip(axes, ["P50", "P99"]):
        for i, (prefix, name, color) in enumerate(DBS):
            vals = [S.get(f"{prefix}-{r}", {}).get(op, {}).get(q, 0) for r, _ in RATIOS]
            ax.bar(x + (i - 1.5) * width, vals, width - 0.02, color=color, label=name)
        ax.set_xticks(x, ["1%", "10%", "50%", "90%"])
        ax.set_xlabel("write share")
        ax.set_ylabel("ms")
        ax.set_title(f"{title} {q.lower()}", fontsize=10, loc="left", color=TEXT)
    axes[0].legend(fontsize=7, loc="upper left")
    fig.tight_layout()
    fig.savefig(OUT / (PREFIX + fname), dpi=170)
    plt.close(fig)


def table(S):
    lines = ["| Run | Reads | Writes | Read p50 / p95 / p99 (ms) | Write p50 / p95 / p99 (ms) | Stale reads (% of reads) | by role | Stale vs acked | Quorum disagreements | Gap p50 (ms) | Errors |",
             "|---|---|---|---|---|---|---|---|---|---|---|"]
    for prefix, name, _ in DBS:
        for r, _ in RATIOS:
            s = S.get(f"{prefix}-{r}")
            if not s:
                continue
            rd, wr = s["read"], s["write"]
            pct = 100.0 * s["stale_reads"] / max(1, rd["Count"])
            roles = ", ".join(f"{k} {v}/{s['reads_by_role'].get(k, 0)}" for k, v in sorted(s["stale_by_role"].items())) or "-"
            lines.append(
                f"| {name}, {r[1:]}% w | {rd['Count']:,} | {wr['Count']:,} | {rd['P50']:.1f} / {rd['P95']:.1f} / {rd['P99']:.1f} | "
                f"{wr['P50']:.0f} / {wr['P95']:.0f} / {wr['P99']:.0f} | {s['stale_reads']:,} ({pct:.1f}%) | {roles} | "
                f"{s['stale_reads_vs_acked']} | {s['quorum_disagreements']:,} | {s['read_after_write_gap']['P50']:.0f} | {s['errors']} |")
    (RES / "summary-table.md").write_text("\n".join(lines) + "\n")


def main():
    for ratio, title in RATIOS:
        data = {p: load(f"{p}-{ratio}") for p, _, _ in DBS}
        per_ratio_figure(ratio, title, data)
    S = summaries()
    stale_chart(S)
    pct_chart(S, "read", "read-percentiles.png", "Read latency")
    pct_chart(S, "write", "write-percentiles.png", "Write latency")
    table(S)
    print("charts in", OUT)


if __name__ == "__main__":
    main()
