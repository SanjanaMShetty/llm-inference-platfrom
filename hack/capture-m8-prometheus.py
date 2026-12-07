#!/usr/bin/env python3
"""Capture vLLM and available DCGM Prometheus time series over an M8 benchmark window."""

from m8_safety import endpoint_url, evidence_path, open_measurement

import argparse
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default=os.environ.get("M8_PROMETHEUS_URL", ""))
    parser.add_argument("--start", type=float, required=True, help="UTC Unix timestamp")
    parser.add_argument("--end", type=float, required=True, help="UTC Unix timestamp")
    parser.add_argument("--step", default="15s", help="Prometheus range query step")
    parser.add_argument("--output", required=True)
    parser.add_argument("--require-gpu-utilization", action="store_true", help="fail if no DCGM utilization series is returned")
    args = parser.parse_args()

    if not args.url:
        parser.error("set M8_PROMETHEUS_URL or pass --url")
    if args.start <= 0 or args.end <= args.start:
        parser.error("--end must be later than a positive --start timestamp")

    origin = endpoint_url(args.url)
    output_path = evidence_path(args.output)
    query = '{__name__=~"vllm.*|DCGM_FI_DEV_GPU_UTIL(_RATIO)?"}'
    params = urllib.parse.urlencode({
        "query": query,
        "start": str(args.start),
        "end": str(args.end),
        "step": args.step,
    })
    url = origin + "/api/v1/query_range?" + params
    request = urllib.request.Request(url, headers={"Accept": "application/json"})
    try:
        with open_measurement(request, timeout=60) as response:
            result = json.load(response)
    except (urllib.error.URLError, TimeoutError, json.JSONDecodeError, UnicodeError) as exc:
        print(f"Prometheus range query failed: {exc}", file=sys.stderr)
        return 1

    if result.get("status") != "success":
        print(f"Prometheus returned an error: {result.get('error', 'unknown error')}", file=sys.stderr)
        return 1

    series = result.get("data", {}).get("result", [])
    names = sorted({
        item.get("metric", {}).get("__name__", "unknown")
        for item in series
    })
    focus_names = [
        name for name in names
        if re.search(r"wait|queue|kv.?cache|cache.*usage", name, flags=re.IGNORECASE)
    ]
    gpu_util_names = [name for name in names if name.startswith("DCGM_FI_DEV_GPU_UTIL")]
    output_path.parent.mkdir(parents=True, exist_ok=True)
    with output_path.open("w", encoding="utf-8") as handle:
        json.dump(result, handle, indent=2)
        handle.write("\n")

    index_path = output_path.with_name(output_path.stem + "-index.txt")
    with index_path.open("w", encoding="utf-8") as handle:
        handle.write("prometheus_query: " + query + "\n")
        handle.write("start_epoch: " + str(args.start) + "\n")
        handle.write("end_epoch: " + str(args.end) + "\n")
        handle.write("step: " + args.step + "\n")
        handle.write("series_count: " + str(len(series)) + "\n")
        handle.write("metric_names:\n")
        handle.writelines("  " + name + "\n" for name in names)
        handle.write("queue_or_kv_candidates:\n")
        handle.writelines("  " + name + "\n" for name in focus_names)
        handle.write("gpu_utilization_metrics:\n")
        handle.writelines("  " + name + "\n" for name in gpu_util_names)
        if not gpu_util_names:
            handle.write("  unavailable (no DCGM GPU utilization series in this window)\n")

    print(f"Captured {len(series)} Prometheus series in {args.output}")
    if gpu_util_names:
        print("GPU utilization metrics: " + ", ".join(gpu_util_names))
    if not focus_names:
        print(
            "No queue/KV metric names matched; check vLLM metrics and PodMonitor targets.",
            file=sys.stderr,
        )
        return 1

    if args.require_gpu_utilization and not gpu_util_names:
        print("No DCGM GPU utilization series matched; verify the exporter target before running load.", file=sys.stderr)
        return 1

    print("Queue/KV metric candidates: " + ", ".join(focus_names))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
