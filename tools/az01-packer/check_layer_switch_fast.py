#!/usr/bin/env python3
"""Verify layer-switch sandbox results meet rebuilt-object and switch-time gates.

Usage:
  python3 tools/az01-packer/check_layer_switch_fast.py WORKDIR [options]
"""

from __future__ import annotations

import argparse
import re
import statistics
import sys
from pathlib import Path

_TS_TAIL_RE = re.compile(r"\s+\[\d{4}-\d{2}-\d{2}T[^\]]*\]\s+\[[^\]]*\]\s+\[[^\]]*\]\s*$")
_T0_RE = re.compile(r"LSW T0\|(\d+)\|(\w+)\|(\d+)\|set=(\d+)\|from=(\d+)\|to=(\d+)\|cpuset=(\d+)")
_NEW_RE = re.compile(r"^LSW NEW\|(\d+)\|([^|]*)\|")


def unwrap_lsw_lines(text: str) -> list[str]:
    """Reassemble Engine logger-wrapped `[W] LSW ...` messages into logical lines."""
    out: list[str] = []
    buf = ""
    for raw in text.splitlines():
        line = _TS_TAIL_RE.sub("", raw).rstrip()
        if line.startswith("qml: "):
            line = line[5:]
        elif len(line) >= 4 and line[0] == "[" and line[2:4] == "] ":
            line = line[4:]

        if line == "LSW" or line.startswith("LSW "):
            if buf:
                out.append(buf)
            buf = line
            if buf.endswith("|"):
                out.append(buf)
                buf = ""
        elif buf:
            if line.startswith(("Error:", "QQuick", "qrc:")) and "|" not in line and "=" not in line:
                out.append(buf)
                buf = ""
                continue
            buf += line
            if buf.endswith("|"):
                out.append(buf)
                buf = ""
    if buf:
        out.append(buf)
    return out


def parse_runs(workdir: Path, arm: str) -> tuple[list[dict], dict[tuple[str, int], int]]:
    """Return (t0_rows, {(run, toggle_idx): total_rebuilt_objects}) for an arm."""
    rows: list[dict] = []
    rebuilt: dict[tuple[str, int], int] = {}
    for log_path in sorted(workdir.glob(f"engine-{arm}-*.log")):
        run = log_path.stem[len("engine-"):]
        for line in unwrap_lsw_lines(log_path.read_text(errors="replace")):
            m_t0 = _T0_RE.search(line)
            if m_t0:
                rows.append({
                    "run": run,
                    "arm": arm,
                    "i": int(m_t0.group(1)),
                    "side": m_t0.group(2),
                    "moved": m_t0.group(5) != m_t0.group(6),
                    "set": int(m_t0.group(4)),
                    "cpuset": int(m_t0.group(7)),
                })
                continue
            m_new = _NEW_RE.match(line)
            if m_new:
                idx = int(m_new.group(1))
                total = 0
                for part in m_new.group(2).split(","):
                    if "=" in part:
                        total += int(part.split("=", 1)[1])
                rebuilt[(run, idx)] = total
    return rows, rebuilt


def evaluate_workdir(
    census_dir: Path,
    timing_dir: Path | None = None,
    arm: str = "pack",
    baseline: str | None = "stock",
    max_rebuilt: int = 15,
    max_cpuset_ratio: float = 0.80,
    max_cpuset_ms: float = 0.0,
) -> tuple[bool, str]:
    """Check layer-switch rebuilt object count and GUI CPU switch time."""
    t_dir = timing_dir or census_dir
    arm_t0, _ = parse_runs(t_dir, arm)
    if not arm_t0:
        return False, f"LAYER_FAST_CHECK FAIL|arm={arm}|reason=no_toggles"

    failures: list[str] = []
    if not all(r["moved"] for r in arm_t0):
        failures.append("toggle_did_not_move")

    rebuilt_med = None
    if max_rebuilt >= 0:
        census_t0, arm_new = parse_runs(census_dir, arm)
        if not census_t0 or len(arm_new) < len(census_t0):
            failures.append("missing_lsw_new_census")
        else:
            rebuilt_med = statistics.median(arm_new[(r["run"], r["i"])] for r in census_t0)
            if rebuilt_med > max_rebuilt:
                failures.append(f"rebuilt_median={rebuilt_med:g}>{max_rebuilt}")

    cpuset_med = statistics.median(r["cpuset"] for r in arm_t0)
    set_med = statistics.median(r["set"] for r in arm_t0)

    if max_cpuset_ms > 0 and cpuset_med > max_cpuset_ms:
        failures.append(f"cpuset_median={cpuset_med:g}>{max_cpuset_ms:g}")

    base_med = None
    if baseline:
        base_t0, _ = parse_runs(t_dir, baseline)
        if base_t0:
            base_med = statistics.median(r["cpuset"] for r in base_t0)
            if base_med > 0 and max_cpuset_ratio > 0 and cpuset_med > base_med * max_cpuset_ratio:
                failures.append(
                    f"cpuset_ratio={cpuset_med / base_med:.2f}>{max_cpuset_ratio:.2f}"
                )

    parts = [
        f"LAYER_FAST_CHECK {'PASS' if not failures else 'FAIL'}",
        f"arm={arm}",
        f"toggles={len(arm_t0)}",
        f"rebuilt_med={rebuilt_med if rebuilt_med is not None else 'na'}",
        f"cpuset_med={cpuset_med:g}ms",
        f"set_med={set_med:g}ms",
    ]
    if base_med is not None:
        parts.append(f"base_cpuset_med={base_med:g}ms")
    if failures:
        parts.append("reasons=" + ",".join(failures))
    return not failures, "|".join(parts)


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("workdir", type=Path, help="Sandbox workdir with LSW_CENSUS=true (or combined) logs")
    ap.add_argument("--timing-dir", type=Path, default=None, help="Optional clean timing workdir (LSW_CENSUS=false)")
    ap.add_argument("--arm", default="pack")
    ap.add_argument("--baseline", default="stock")
    ap.add_argument("--max-rebuilt", type=int, default=15)
    ap.add_argument("--max-cpuset-ratio", type=float, default=0.80)
    ap.add_argument("--max-cpuset-ms", type=float, default=0.0)
    args = ap.parse_args()
    ok, line = evaluate_workdir(
        args.workdir,
        timing_dir=args.timing_dir,
        arm=args.arm,
        baseline=args.baseline or None,
        max_rebuilt=args.max_rebuilt,
        max_cpuset_ratio=args.max_cpuset_ratio,
        max_cpuset_ms=args.max_cpuset_ms,
    )
    print(line, flush=True)
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
