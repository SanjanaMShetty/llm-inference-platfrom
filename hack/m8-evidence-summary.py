#!/usr/bin/env python3
"""Aggregate M8 request CSVs and report usable output-token evidence."""
from m8_safety import evidence_directory, evidence_path

import csv
import os
import sys


def main():
    if len(sys.argv) != 2:
        print("usage: m8-evidence-summary.py RUN_DIR", file=sys.stderr)
        return 2
    run_dir = evidence_directory(sys.argv[1])
    files = sorted(run_dir.glob("*.csv"))
    if not files:
        print(f"No benchmark CSV files found in {run_dir}", file=sys.stderr)
        return 1

    total_requests = 0
    total_dispatched = 0
    total_success = 0
    total_known_tokens = 0
    total_token_coverage = 0
    total_429_503 = 0
    all_success_usage_known = True
    for path in files:
        with evidence_path(path).open(newline="", encoding="utf-8") as handle:
            rows = [row for row in csv.DictReader(handle) if row.get("warmup") == "false"]
        dispatched = [row for row in rows if row.get("started_epoch")]
        successful = [
            row for row in dispatched
            if row.get("status") == "200" and not row.get("error")
        ]
        known = [
            row for row in successful
            if row.get("completion_tokens", "") != ""
        ]
        failures = len(rows) - len(successful)
        rejected = sum(1 for row in rows if row.get("status") in {"429", "503"})
        total_requests += len(rows)
        total_dispatched += len(dispatched)
        total_success += len(successful)
        total_token_coverage += len(known)
        total_429_503 += rejected
        total_known_tokens += sum(int(row["completion_tokens"]) for row in known)
        if len(known) != len(successful):
            all_success_usage_known = False
        print(
            f"{os.path.basename(path)}: scheduled={len(rows)} dispatched={len(dispatched)} "
            f"success={len(successful)} failed_or_not_dispatched={failures} "
            f"http_429_503={rejected} usage_coverage={len(known)}/{len(successful)}"
        )

    print(f"all_runs_scheduled_requests: {total_requests}")
    print(f"all_runs_dispatched_requests: {total_dispatched}")
    print(f"all_runs_successful_requests: {total_success}")
    print(f"all_runs_http_429_or_503: {total_429_503}")
    print(f"completion_token_usage_coverage: {total_token_coverage}/{total_success}")
    if all_success_usage_known and total_success:
        print(f"exact_total_successful_completion_tokens: {total_known_tokens}")
    else:
        print("exact_total_successful_completion_tokens: unavailable (usage missing for at least one success)")
        print(f"known_completion_tokens_only: {total_known_tokens}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
