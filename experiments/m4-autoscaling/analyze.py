#!/usr/bin/env python3
"""Summarize autoscaled and peak-static replica-seconds from the M4 CSV."""

import argparse
import csv
import json
from datetime import datetime
from pathlib import Path

RAW_DIR = Path(__file__).resolve().parent / "raw"


def raw_file(value: str) -> Path:
    """Resolve a CLI file only when it stays inside the experiment raw folder."""
    candidate = Path(value)
    if not candidate.is_absolute():
        candidate = Path.cwd() / candidate
    resolved = candidate.resolve()
    try:
        resolved.relative_to(RAW_DIR.resolve())
    except ValueError as exc:
        raise argparse.ArgumentTypeError("input files must be inside experiments/m4-autoscaling/raw") from exc
    return resolved


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("csv", nargs="?", default=str(RAW_DIR / "queue-replicas-ttft.csv"), type=raw_file)
    parser.add_argument("--replica-hour-cost", type=float, default=0.0,
                        help="optional estimated cost for one replica-hour")
    parser.add_argument("--pods-json", type=raw_file, help="kubectl pod JSON captured by the kind ramp")
    parser.add_argument("--start-utc", type=raw_file, help="UTC timestamp captured before the load job was created")
    args = parser.parse_args()
    with Path(args.csv).open(newline="", encoding="utf-8") as handle:
        rows = list(csv.DictReader(handle))
    points = []
    staged_points = []
    for row in rows:
        try:
            point = (float(row["elapsed_seconds"]), int(row["desired_replicas"]))
            points.append(point)
            staged_points.append((point[0], point[1], row.get("stage", "")))
        except (KeyError, TypeError, ValueError):
            continue
    points.sort()
    if len(points) < 2:
        raise SystemExit("at least two valid time samples are required")

    auto_replica_seconds = 0.0
    for (t0, replicas), (t1, _) in zip(points, points[1:]):
        auto_replica_seconds += max(0.0, t1 - t0) * replicas
    duration = points[-1][0] - points[0][0]
    peak = max(replicas for _, replicas in points)
    static_replica_seconds = duration * peak
    scale_events = sum(1 for (_, a), (_, b) in zip(points, points[1:]) if a != b)
    steady_events = sum(
        1 for (_, a, stage_a), (_, b, stage_b) in zip(staged_points, staged_points[1:])
        if stage_a == "sustained" and stage_b == "sustained" and a != b
    )

    print(f"duration_seconds: {duration:.1f}")
    print(f"peak_replicas: {peak}")
    print(f"scale_events_observed: {scale_events}")
    print(f"scale_events_during_sustained_stage: {steady_events}")
    print(f"autoscaled_replica_seconds: {auto_replica_seconds:.1f}")
    print(f"static_peak_replica_seconds: {static_replica_seconds:.1f}")
    if static_replica_seconds:
        savings = 100 * (1 - auto_replica_seconds / static_replica_seconds)
        print(f"replica_seconds_reduction_percent: {savings:.1f}")
    if args.replica_hour_cost > 0:
        rate = args.replica_hour_cost / 3600
        print(f"autoscaled_cost_estimate: {auto_replica_seconds * rate:.4f}")
        print(f"static_peak_cost_estimate: {static_replica_seconds * rate:.4f}")
        print("cost_basis: estimate from supplied per-replica-hour rate; not billing data")

    if args.pods_json and args.start_utc:
        start = datetime.fromisoformat(args.start_utc.read_text(encoding="utf-8").strip().replace("Z", "+00:00"))
        pods = json.loads(args.pods_json.read_text(encoding="utf-8")).get("items", [])
        candidates = []
        for pod in pods:
            metadata = pod.get("metadata", {})
            created = metadata.get("creationTimestamp")
            if not created:
                continue
            created_at = datetime.fromisoformat(created.replace("Z", "+00:00"))
            if created_at < start:
                continue
            conditions = {c.get("type"): c for c in pod.get("status", {}).get("conditions", [])}
            scheduled = conditions.get("PodScheduled", {}).get("lastTransitionTime")
            ready = conditions.get("Ready", {}).get("lastTransitionTime")
            containers = pod.get("status", {}).get("containerStatuses", [])
            started = containers[0].get("state", {}).get("running", {}).get("startedAt") if containers else None
            if not (scheduled and ready and started):
                continue
            scheduled_at = datetime.fromisoformat(scheduled.replace("Z", "+00:00"))
            started_at = datetime.fromisoformat(started.replace("Z", "+00:00"))
            ready_at = datetime.fromisoformat(ready.replace("Z", "+00:00"))
            candidates.append((created_at, scheduled_at, started_at, ready_at))
        if candidates:
            created_at, scheduled_at, started_at, ready_at = min(candidates, key=lambda item: item[3])
            seconds = lambda later, earlier: (later - earlier).total_seconds()
            print(f"new_pod_trigger_to_creation_seconds: {seconds(created_at, start):.3f}")
            print(f"new_pod_scheduling_seconds: {seconds(scheduled_at, created_at):.3f}")
            print(f"new_pod_image_pull_and_setup_seconds: {seconds(started_at, scheduled_at):.3f}")
            print(f"new_pod_model_load_to_ready_seconds: {seconds(ready_at, started_at):.3f}")
            print(f"new_pod_total_to_ready_seconds: {seconds(ready_at, start):.3f}")
        else:
            print("new_pod_timing: no new Ready pod found after the recorded load start")


if __name__ == "__main__":
    main()
