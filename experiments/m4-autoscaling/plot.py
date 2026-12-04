#!/usr/bin/env python3
"""Render the M4 queue, replica and p95 TTFT samples as a standalone SVG."""

import argparse
import csv
import html
from pathlib import Path
from typing import Optional, Union

RAW_DIR = Path(__file__).resolve().parent / "raw"
SOURCE_PATH = RAW_DIR / "queue-replicas-ttft.csv"
TARGET_PATH = RAW_DIR / "queue-replicas-ttft.svg"
WIDTH, PANEL_HEIGHT, LEFT, RIGHT = 960, 190, 100, 32
TOP = 42
Sample = dict[str, Union[float, str]]
Panel = tuple[str, str, str, Optional[float]]
PANELS = [
    ("replicas", "Desired replicas", "#2563eb", 1.0),
    ("queue", "Waiting requests", "#059669", None),
    ("ttft", "p95 TTFT (seconds)", "#dc2626", 2.0),
]


def escape(value: str) -> str:
    return html.escape(value, quote=True)


def load_samples(source: Path) -> list[Sample]:
    with source.open(newline="", encoding="utf-8") as handle:
        rows = list(csv.DictReader(handle))
    if len(rows) < 2:
        raise SystemExit(f"need at least two samples in {source}")

    samples = []
    for row in rows:
        try:
            sample = {
                "stage": row.get("stage", ""),
                "x": float(row["elapsed_seconds"]),
                "replicas": float(row["desired_replicas"]),
                "queue": float(row["waiting_requests"]),
                "ttft": float(row["p95_ttft_seconds"]),
            }
        except (KeyError, TypeError, ValueError):
            continue
        samples.append(sample)
    if len(samples) < 2:
        raise SystemExit(f"no valid samples in {source}")
    return samples


def chart_header(height: int) -> list[str]:
    return [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{WIDTH}" height="{height}" viewBox="0 0 {WIDTH} {height}">',
        '<rect width="100%" height="100%" fill="#ffffff"/>',
        '<style>text{font-family:Segoe UI,Arial,sans-serif;fill:#202124}.axis{stroke:#8a8f98;stroke-width:1}.grid{stroke:#e3e6eb;stroke-width:1}.series{fill:none;stroke-width:2.5}</style>',
        '<text x="32" y="28" font-size="18" font-weight="600">M4 synthetic ramp: queue, replicas and p95 TTFT</text>',
    ]


def draw_panel(parts: list[str], samples: list[Sample], panel: Panel, index: int, x_min: float, x_max: float, plot_width: float, transition: Optional[float]) -> None:
    key, label, color, target = panel
    y0 = TOP + index * PANEL_HEIGHT
    y1 = y0 + PANEL_HEIGHT - 28
    values = [float(sample[key]) for sample in samples]
    max_value = max(values + ([target] if target else [0]))
    if key == "replicas":
        max_value = max(max_value, 2)
    if max_value <= 0:
        max_value = 1
    max_value *= 1.12
    parts.extend([
        f'<text x="{LEFT}" y="{y0 - 8}" font-size="14" font-weight="600">{escape(label)}</text>',
        f'<line class="axis" x1="{LEFT}" y1="{y0}" x2="{LEFT}" y2="{y1}"/>',
        f'<line class="axis" x1="{LEFT}" y1="{y1}" x2="{WIDTH-RIGHT}" y2="{y1}"/>',
    ])
    for grid in range(4):
        fraction = grid / 3
        y = y1 - fraction * (y1 - y0)
        value = max_value * fraction
        parts.extend([
            f'<line class="grid" x1="{LEFT}" y1="{y:.1f}" x2="{WIDTH-RIGHT}" y2="{y:.1f}"/>',
            f'<text x="{LEFT-9}" y="{y+4:.1f}" text-anchor="end" font-size="10">{value:.2g}</text>',
        ])
    if target is not None:
        draw_target(parts, float(target), max_value, y0, y1)
    coordinates = [
        f"{LEFT + (float(sample['x']) - x_min) / (x_max - x_min) * plot_width:.1f},"
        f"{y1 - float(sample[key]) / max_value * (y1 - y0):.1f}"
        for sample in samples
    ]
    parts.append(f'<polyline class="series" stroke="{color}" points="{" ".join(coordinates)}"/>')
    if transition is not None:
        draw_transition(parts, transition, x_min, x_max, plot_width, y0, y1, index)


def draw_target(parts: list[str], target: float, max_value: float, y0: float, y1: float) -> None:
    y = y1 - target / max_value * (y1 - y0)
    parts.extend([
        f'<line x1="{LEFT}" y1="{y:.1f}" x2="{WIDTH-RIGHT}" y2="{y:.1f}" stroke="#7c3aed" stroke-dasharray="6 4"/>',
        f'<text x="{WIDTH-RIGHT-4}" y="{y-4:.1f}" text-anchor="end" font-size="10" fill="#7c3aed">target {target:g}</text>',
    ])


def draw_transition(parts: list[str], transition: float, x_min: float, x_max: float, plot_width: float, y0: float, y1: float, index: int) -> None:
    x = LEFT + (transition - x_min) / (x_max - x_min) * plot_width
    parts.append(f'<line x1="{x:.1f}" y1="{y0}" x2="{x:.1f}" y2="{y1}" stroke="#111827" stroke-dasharray="3 4"/>')
    if index == 0:
        parts.append(f'<text x="{x+4:.1f}" y="{y0+12}" font-size="10">sustained stage</text>')


def render_svg(samples: list[Sample]) -> str:
    height = TOP + PANEL_HEIGHT * len(PANELS) + 56
    plot_width = WIDTH - LEFT - RIGHT
    x_min, x_max = float(samples[0]["x"]), float(samples[-1]["x"])
    if x_max <= x_min:
        x_max = x_min + 1
    transition = next((float(sample["x"]) for sample in samples if sample["stage"] == "sustained"), None)
    parts = chart_header(height)
    for index, panel in enumerate(PANELS):
        draw_panel(parts, samples, panel, index, x_min, x_max, plot_width, transition)
    parts.extend([
        f'<text x="{LEFT + plot_width/2:.1f}" y="{height-12}" text-anchor="middle" font-size="12">Elapsed seconds from load start</text>',
        "</svg>",
    ])
    return "\n".join(parts) + "\n"


def main() -> None:
    argparse.ArgumentParser().parse_args()
    svg = render_svg(load_samples(SOURCE_PATH))
    TARGET_PATH.parent.mkdir(parents=True, exist_ok=True)
    TARGET_PATH.write_text(svg, encoding="utf-8")
    print(f"wrote {TARGET_PATH}")


if __name__ == "__main__":
    main()
