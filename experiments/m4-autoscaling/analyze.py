#!/usr/bin/env python3
"""Summarize autoscaled and peak-static replica-seconds from the M4 CSV."""

import argparse
import csv
import json
from datetime import datetime
from pathlib import Path

RAW_DIR = Path(__file__).resolve().parent / "raw"
CSV_PATH = RAW_DIR / "queue-replicas-ttft.csv"
PODS_PATH = RAW_DIR / "pods.json"
START_PATH = RAW_DIR / "run-start-utc.txt"
UTC_SUFFIX = "+00:00"


def load_samples() -> tuple[list[tuple[float, int]], list[tuple[float, int, str]]]:
    with CSV_PATH.open(newline="", encoding="utf-8") as handle:
        rows = csv.DictReader(handle)

        points = []
        staged_points = []
        for row in rows:
            try:
                point = (float(row["elapsed_seconds"]), int(row["desired_replicas"]))
            except (KeyError, TypeError, ValueError):
                continue
            points.append(point)
            staged_points.append((point[0], point[1], row.get("stage", "")))

    points.sort()
    staged_points.sort()
    return points, staged_points


def replica_usage(points: list[tuple[float, int]]) -> tuple[float, int, float, float, int]:
    auto_seconds = sum(
        max(0.0, t1 - t0) * replicas
        for (t0, replicas), (t1, _) in zip(points, points[1:])
    )
    duration = points[-1][0] - points[0][0]
    peak = max(replicas for _, replicas in points)
    static_seconds = duration * peak
    events = sum(1 for (_, before), (_, after) in zip(points, points[1:]) if before != after)
    return auto_seconds, peak, static_seconds, duration, events


def sustained_scale_events(points: list[tuple[float, int, str]]) -> int:
    return sum(
        1
        for before, after in zip(points, points[1:])
        if before[2] == "sustained" and after[2] == "sustained" and before[1] != after[1]
    )


def report_replica_usage(points: list[tuple[float, int]], staged_points: list[tuple[float, int, str]]) -> tuple[float, float]:
    auto_seconds, peak, static_seconds, duration, events = replica_usage(points)
    print(f"duration_seconds: {duration:.1f}")
    print(f"peak_replicas: {peak}")
    print(f"scale_events_observed: {events}")
    print(f"scale_events_during_sustained_stage: {sustained_scale_events(staged_points)}")
    print(f"autoscaled_replica_seconds: {auto_seconds:.1f}")
    print(f"static_peak_replica_seconds: {static_seconds:.1f}")
    if static_seconds:
        reduction = 100 * (1 - auto_seconds / static_seconds)
        print(f"replica_seconds_reduction_percent: {reduction:.1f}")
    return auto_seconds, static_seconds


def report_cost(args: argparse.Namespace, auto_seconds: float, static_seconds: float) -> None:
    if args.replica_hour_cost <= 0:
        return
    rate = args.replica_hour_cost / 3600
    print(f"autoscaled_cost_estimate: {auto_seconds * rate:.4f}")
    print(f"static_peak_cost_estimate: {static_seconds * rate:.4f}")
    print("cost_basis: estimate from supplied per-replica-hour rate; not billing data")


def parse_timestamp(value: str) -> datetime:
    return datetime.fromisoformat(value.replace("Z", UTC_SUFFIX))


def pod_ready_times(pod: dict, start: datetime) -> tuple[datetime, datetime, datetime, datetime] | None:
    metadata = pod.get("metadata", {})
    created = metadata.get("creationTimestamp")
    if not created:
        return None
    created_at = parse_timestamp(created)
    if created_at < start:
        return None

    conditions = {c.get("type"): c for c in pod.get("status", {}).get("conditions", [])}
    scheduled = conditions.get("PodScheduled", {}).get("lastTransitionTime")
    ready = conditions.get("Ready", {}).get("lastTransitionTime")
    containers = pod.get("status", {}).get("containerStatuses", [])
    started = containers[0].get("state", {}).get("running", {}).get("startedAt") if containers else None
    if not (scheduled and ready and started):
        return None
    return created_at, parse_timestamp(scheduled), parse_timestamp(started), parse_timestamp(ready)


def report_pod_timing() -> None:
    if not PODS_PATH.exists() or not START_PATH.exists():
        return
    start = parse_timestamp(START_PATH.read_text(encoding="utf-8").strip())
    pods = json.loads(PODS_PATH.read_text(encoding="utf-8")).get("items", [])
    candidates = [times for pod in pods if (times := pod_ready_times(pod, start)) is not None]
    if not candidates:
        print("new_pod_timing: no new Ready pod found after the recorded load start")
        return
    created, scheduled, started, ready = min(candidates, key=lambda times: times[3])
    seconds = lambda later, earlier: (later - earlier).total_seconds()
    print(f"new_pod_trigger_to_creation_seconds: {seconds(created, start):.3f}")
    print(f"new_pod_scheduling_seconds: {seconds(scheduled, created):.3f}")
    print(f"new_pod_image_pull_and_setup_seconds: {seconds(started, scheduled):.3f}")
    print(f"new_pod_model_load_to_ready_seconds: {seconds(ready, started):.3f}")
    print(f"new_pod_total_to_ready_seconds: {seconds(ready, start):.3f}")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--replica-hour-cost", type=float, default=0.0,
                        help="optional estimated cost for one replica-hour")
    args = parser.parse_args()
    points, staged_points = load_samples()
    if len(points) < 2:
        raise SystemExit("at least two valid time samples are required")
    auto_seconds, static_seconds = report_replica_usage(points, staged_points)
    report_cost(args, auto_seconds, static_seconds)
    report_pod_timing()


if __name__ == "__main__":
    main()
