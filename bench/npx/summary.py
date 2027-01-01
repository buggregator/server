#!/usr/bin/env python3
"""Median and range of results/<side>-<round>.txt, as Markdown rows."""
import glob, re, statistics as st
def load(side):
    runs = []
    for f in sorted(glob.glob(f"results/{side}-[0-9].txt")):
        runs.append(dict(l.rstrip("\n").split("=", 1) for l in open(f) if "=" in l))
    return runs
def row(name, vals, unit="", d=0):
    vals = [float(v) for v in vals]
    f = lambda v: f"{v:,.{d}f}"
    print(f"{name:34} n={len(vals)} median {f(st.median(vals))}{unit}  ({f(min(vals))} to {f(max(vals))})")
MB = 1e6
for side in ("npx", "ours"):
    R = load(side); print(f"== {side}: {len(R)} runs; errors:", [r["error"] for r in R if "error" in r])
    print("loads", [r["load"].split()[0] for r in R], "at", [r["at"] for r in R])
    print("versions", {r["version"] for r in R}, {r.get("inspector") for r in R}, {r["browser"] for r in R}, {r.get("events") for r in R})
    for k in ("install_s", "first_start_s", "warm_start_s"): row(k, [r[k] for r in R], " s", 2)
    row("nothing -> page", [float(r["install_s"]) + float(r["first_start_s"]) for r in R], " s", 1)
    for k in ("install_rx", "first_start_rx", "warm_rx"): row(k, [int(r[k]) / MB for r in R], " MB", 2)
    for k in [k for k in R[0] if k.endswith("_du")]:
        v = [r[k].split() for r in R]
        row(k + " on disk", [int(x[0]) * 1024 / MB for x in v], " MB", 1); row(k + " bytes", [int(x[1]) / MB for x in v], " MB", 1); row(k + " files", [x[2] for x in v])
    if side == "npx": row("packages", [r["packages"] for r in R])
    for k in ("mem_rest", "mem_page", "mem_work"):
        v = [r[k].split("|") for r in R]
        row(k + " processes", [x[0] for x in v]); row(k + " PSS", [int(x[1]) * 1024 / MB for x in v], " MB", 1); row(k + " cgroup anon", [int(x[3]) / MB for x in v], " MB", 1)
    print("written", [r["container_written"] for r in R])
