#!/usr/bin/env python3
"""Render the M4 queue, replica and p95 TTFT samples as a standalone SVG."""

import csv
import html
import sys
from pathlib import Path

RAW_DIR = Path(__file__).resolve().parent / "raw"


def raw_file(value: str) -> Path:
    """Resolve an input/output file only when it stays inside the raw folder."""
    candidate = Path(value)
    if not candidate.is_absolute():
        candidate = Path.cwd() / candidate
    resolved = candidate.resolve()
    try:
        resolved.relative_to(RAW_DIR.resolve())
    except ValueError as exc:
        raise SystemExit("input and output files must be inside experiments/m4-autoscaling/raw") from exc
    return resolved


def main() -> None:
    source = raw_file(sys.argv[1]) if len(sys.argv) > 1 else RAW_DIR / "queue-replicas-ttft.csv"
    target = raw_file(sys.argv[2]) if len(sys.argv) > 2 else source.with_suffix(".svg")
    with source.open(newline="", encoding="utf-8") as handle:
        rows = list(csv.DictReader(handle))
    if len(rows) < 2:
        raise SystemExit(f"need at least two samples in {source}")

    samples = []
    for row in rows:
        try:
            samples.append({
                "stage": row.get("stage", ""),
                "x": float(row["elapsed_seconds"]),
                "replicas": float(row["desired_replicas"]),
                "queue": float(row["waiting_requests"]),
                "ttft": float(row["p95_ttft_seconds"]),
            })
        except (KeyError, TypeError, ValueError):
            continue
    if len(samples) < 2:
        raise SystemExit(f"no valid samples in {source}")

    width, panel_h, left, right = 960, 190, 100, 32
    top = 42
    height = top + panel_h * 3 + 56
    plot_w = width - left - right
    x_min, x_max = samples[0]["x"], samples[-1]["x"]
    if x_max <= x_min:
        x_max = x_min + 1
    transition = next((s["x"] for s in samples if s["stage"] == "sustained"), None)

    def escape(value: str) -> str:
        return html.escape(value, quote=True)

    parts = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" viewBox="0 0 {width} {height}">',
        '<rect width="100%" height="100%" fill="#ffffff"/>',
        '<style>text{font-family:Segoe UI,Arial,sans-serif;fill:#202124}.axis{stroke:#8a8f98;stroke-width:1}.grid{stroke:#e3e6eb;stroke-width:1}.series{fill:none;stroke-width:2.5}</style>',
        '<text x="32" y="28" font-size="18" font-weight="600">M4 synthetic ramp: queue, replicas and p95 TTFT</text>',
    ]
    panels = [
        ("replicas", "Desired replicas", "#2563eb", 1.0),
        ("queue", "Waiting requests", "#059669", None),
        ("ttft", "p95 TTFT (seconds)", "#dc2626", 2.0),
    ]
    for index, (key, label, color, target_value) in enumerate(panels):
        y0 = top + index * panel_h
        y1 = y0 + panel_h - 28
        vals = [s[key] for s in samples]
        max_v = max(vals + ([target_value] if target_value else [0]))
        if key == "replicas":
            max_v = max(max_v, 2)
        if max_v <= 0:
            max_v = 1
        max_v *= 1.12
        parts.append(f'<text x="{left}" y="{y0 - 8}" font-size="14" font-weight="600">{escape(label)}</text>')
        parts.append(f'<line class="axis" x1="{left}" y1="{y0}" x2="{left}" y2="{y1}"/>')
        parts.append(f'<line class="axis" x1="{left}" y1="{y1}" x2="{width-right}" y2="{y1}"/>')
        for grid in range(4):
            frac = grid / 3
            y = y1 - frac * (y1 - y0)
            val = max_v * frac
            parts.append(f'<line class="grid" x1="{left}" y1="{y:.1f}" x2="{width-right}" y2="{y:.1f}"/>')
            parts.append(f'<text x="{left-9}" y="{y+4:.1f}" text-anchor="end" font-size="10">{val:.2g}</text>')
        if target_value is not None:
            y = y1 - target_value / max_v * (y1 - y0)
            parts.append(f'<line x1="{left}" y1="{y:.1f}" x2="{width-right}" y2="{y:.1f}" stroke="#7c3aed" stroke-dasharray="6 4"/>')
            parts.append(f'<text x="{width-right-4}" y="{y-4:.1f}" text-anchor="end" font-size="10" fill="#7c3aed">target {target_value:g}</text>')
        coords = []
        for sample in samples:
            x = left + (sample["x"] - x_min) / (x_max - x_min) * plot_w
            y = y1 - sample[key] / max_v * (y1 - y0)
            coords.append(f"{x:.1f},{y:.1f}")
        parts.append(f'<polyline class="series" stroke="{color}" points="{" ".join(coords)}"/>')
        if transition is not None:
            x = left + (transition - x_min) / (x_max - x_min) * plot_w
            parts.append(f'<line x1="{x:.1f}" y1="{y0}" x2="{x:.1f}" y2="{y1}" stroke="#111827" stroke-dasharray="3 4"/>')
            if index == 0:
                parts.append(f'<text x="{x+4:.1f}" y="{y0+12}" font-size="10">sustained stage</text>')
    parts.append(f'<text x="{left + plot_w/2:.1f}" y="{height-12}" text-anchor="middle" font-size="12">Elapsed seconds from load start</text>')
    parts.append("</svg>")
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text("\n".join(parts) + "\n", encoding="utf-8")
    print(f"wrote {target}")


if __name__ == "__main__":
    main()
