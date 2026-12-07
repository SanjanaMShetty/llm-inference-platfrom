#!/usr/bin/env python3
"""Summarize request outcomes around a measured Kubernetes rollout."""
import argparse
import csv
from m8_safety import evidence_path


def completion_epoch(row):
    if row.get("finished_epoch"):
        return float(row["finished_epoch"])
    return float(row["started_epoch"]) + float(row["total_ms"]) / 1000


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--input", required=True)
    parser.add_argument("--rollout-start", required=True, type=float)
    parser.add_argument("--ready-epoch", type=float)
    parser.add_argument("--output", required=True)
    args = parser.parse_args()
    if args.ready_epoch is not None and args.ready_epoch < args.rollout_start:
        parser.error("--ready-epoch cannot precede --rollout-start")

    input_path = evidence_path(args.input)
    output_path = evidence_path(args.output)
    output_path.parent.mkdir(parents=True, exist_ok=True)
    with input_path.open(newline="", encoding="utf-8") as handle:
        rows = [row for row in csv.DictReader(handle) if row.get("warmup") == "false"]

    dispatched = [row for row in rows if row.get("started_epoch")]
    successful = [
        row for row in dispatched
        if row.get("status") == "200" and not row.get("error")
    ]
    first_after_restart = min(
        (completion_epoch(row) for row in successful if float(row["started_epoch"]) >= args.rollout_start),
        default=None,
    )
    result = [
        f"requests_scheduled: {len(rows)}",
        f"requests_dispatched: {len(dispatched)}",
        f"requests_succeeded: {len(successful)}",
        f"requests_succeeded_before_restart: {sum(completion_epoch(row) < args.rollout_start for row in successful)}",
        f"requests_failed_or_not_dispatched: {len(rows) - len(successful)}",
        f"http_429_or_503: {sum(row.get('status') in {'429', '503'} for row in rows)}",
        f"rollout_started_epoch: {args.rollout_start:.3f}",
    ]
    if first_after_restart is None:
        result.append("first_successful_new_request_after_restart: none")
    else:
        result.append(f"first_successful_new_request_after_restart_epoch: {first_after_restart:.3f}")
        result.append(f"restart_to_first_success_seconds: {first_after_restart - args.rollout_start:.3f}")
    if args.ready_epoch is None:
        result.append("deployment_ready_epoch: unavailable (rollout did not complete)")
    else:
        elapsed = args.ready_epoch - args.rollout_start
        result.append(f"deployment_ready_epoch: {args.ready_epoch:.3f}")
        result.append(f"rollout_to_ready_seconds: {elapsed:.3f}")
        first_after_ready = min(
            (completion_epoch(row) for row in successful if float(row["started_epoch"]) >= args.ready_epoch),
            default=None,
        )
        if first_after_ready is None:
            result.append("first_successful_new_request_after_ready: none")
        else:
            result.append(f"first_successful_new_request_after_ready_epoch: {first_after_ready:.3f}")
            result.append(f"ready_to_first_success_seconds: {first_after_ready - args.ready_epoch:.3f}")
    with output_path.open("w", encoding="utf-8") as handle:
        handle.write("\n".join(result) + "\n")
    print("\n".join(result))
    print(f"Rollout summary saved to {args.output}")


if __name__ == "__main__":
    main()
