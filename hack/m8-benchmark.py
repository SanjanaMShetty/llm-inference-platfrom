#!/usr/bin/env python3
"""OpenAI-compatible streaming benchmark for the M8 GPU evidence run."""

import argparse
import concurrent.futures
import csv
import json
import math
import os
import statistics
import sys
import threading
import time
import urllib.error
import urllib.request


FIELDS = [
    "request_id",
    "mode",
    "warmup",
    "scheduled_epoch",
    "started_epoch",
    "finished_epoch",
    "status",
    "ttft_ms",
    "mean_inter_chunk_ms",
    "completion_tokens",
    "content_chunks",
    "total_ms",
    "error",
]


def percentile(values, quantile):
    if not values:
        return None
    ordered = sorted(values)
    index = max(0, math.ceil(quantile * len(ordered)) - 1)
    return ordered[index]


MIN_P95_SAMPLES = 100
MIN_P99_SAMPLES = 1000


def print_latency_summary(label, values):
    count = len(values)
    if not count:
        print(f"{label} samples=0 p50=unavailable p95=unavailable p99=unavailable")
        return

    parts = [f"{label} samples={count}", f"p50={percentile(values, 0.50):.1f}"]
    if count >= MIN_P95_SAMPLES:
        parts.append(f"p95={percentile(values, 0.95):.1f}")
    else:
        parts.append(f"p95=unavailable(<{MIN_P95_SAMPLES} samples)")
    if count >= MIN_P99_SAMPLES:
        parts.append(f"p99={percentile(values, 0.99):.1f}")
    else:
        parts.append(f"p99=unavailable(<{MIN_P99_SAMPLES} samples)")
    print(" ".join(parts))


def request_once(args, prompt, request_id, mode, warmup=False, scheduled_epoch=None):
    started_epoch = time.time()
    started = time.monotonic()
    url = args.url.rstrip("/") + "/v1/chat/completions"
    payload = {
        "model": args.model,
        "stream": True,
        "stream_options": {"include_usage": True},
        "max_tokens": args.max_tokens,
        "messages": [{"role": "user", "content": prompt}],
    }
    headers = {"Content-Type": "application/json"}
    api_key = os.environ.get("M8_API_KEY", "")
    if api_key:
        headers["Authorization"] = "Bearer " + api_key

    record = {
        "request_id": request_id,
        "mode": mode,
        "warmup": str(warmup).lower(),
        "scheduled_epoch": scheduled_epoch or started_epoch,
        "started_epoch": started_epoch,
        "finished_epoch": "",
        "status": 0,
        "ttft_ms": "",
        "mean_inter_chunk_ms": "",
        "completion_tokens": "",
        "content_chunks": 0,
        "total_ms": "",
        "error": "",
    }
    first_chunk = None
    last_chunk = None
    chunk_intervals = []
    try:
        request = urllib.request.Request(
            url,
            data=json.dumps(payload).encode("utf-8"),
            headers=headers,
            method="POST",
        )
        with urllib.request.urlopen(request, timeout=args.timeout) as response:
            record["status"] = response.status
            if response.status != 200:
                record["error"] = "unexpected HTTP status"
            else:
                saw_done = False
                for raw_line in response:
                    if time.monotonic() - started >= args.timeout:
                        raise TimeoutError("request exceeded the benchmark time limit")
                    line = raw_line.decode("utf-8", errors="replace").strip()
                    if not line.startswith("data:"):
                        continue
                    data = line[len("data:"):].strip()
                    if data == "[DONE]":
                        saw_done = True
                        break
                    try:
                        event = json.loads(data)
                    except json.JSONDecodeError as exc:
                        record["error"] = "invalid SSE JSON: " + str(exc)
                        break

                    usage = event.get("usage")
                    if isinstance(usage, dict) and isinstance(usage.get("completion_tokens"), int):
                        record["completion_tokens"] = usage["completion_tokens"]

                    choices = event.get("choices") or []
                    if not choices:
                        continue
                    delta = choices[0].get("delta") or {}
                    content = delta.get("content")
                    if not content:
                        continue
                    now = time.monotonic()
                    if first_chunk is None:
                        first_chunk = now
                        record["ttft_ms"] = round((now - started) * 1000, 3)
                    if last_chunk is not None:
                        chunk_intervals.append((now - last_chunk) * 1000)
                    last_chunk = now
                    record["content_chunks"] += 1

                if not saw_done and not record["error"]:
                    record["error"] = "stream ended without [DONE]"
                if chunk_intervals:
                    record["mean_inter_chunk_ms"] = round(statistics.fmean(chunk_intervals), 3)
    except urllib.error.HTTPError as exc:
        record["status"] = exc.code
        detail = exc.read(4096).decode("utf-8", errors="replace").replace("\n", " ")
        record["error"] = detail[:500] or "HTTP error"
    except Exception as exc:  # Network, timeout, and stream read failures are measurements too.
        record["error"] = str(exc)[:500]

    elapsed = time.monotonic() - started
    record["total_ms"] = round(elapsed * 1000, 3)
    record["finished_epoch"] = started_epoch + elapsed
    return record


def summarize(records, offered_seconds, drain_seconds, mode, output_path, offered_rate=None):
    measured = [record for record in records if record["warmup"] == "false"]
    successful = [
        record
        for record in measured
        if record["status"] == 200 and not record["error"]
    ]
    failures = len(measured) - len(successful)
    ttft = [float(record["ttft_ms"]) for record in successful if record["ttft_ms"] != ""]
    inter_chunk = [
        float(record["mean_inter_chunk_ms"])
        for record in successful
        if record["mean_inter_chunk_ms"] != ""
    ]
    known_tokens = [
        int(record["completion_tokens"])
        for record in successful
        if record["completion_tokens"] != ""
    ]
    print(
        f"mode={mode} offered_rate={offered_rate or 'closed-loop'} "
        f"requests={len(measured)} success={len(successful)} errors={failures} "
        f"error_rate={(failures / len(measured) if measured else 0):.3f}"
    )
    print_latency_summary("TTFT ms", ttft)
    print_latency_summary("Mean inter-chunk ms", inter_chunk)
    wall_seconds = offered_seconds + drain_seconds
    print(
        f"offered_window_seconds={offered_seconds:.3f} drain_seconds={drain_seconds:.3f} "
        f"cohort_wall_seconds={wall_seconds:.3f} "
        f"cohort_successful_requests_per_second={len(successful) / wall_seconds:.2f}"
    )
    if successful and len(known_tokens) == len(successful):
        print(
            f"Observed completion tokens={sum(known_tokens)} "
            f"cohort_completion_tokens_per_second={sum(known_tokens) / wall_seconds:.2f}"
        )
    else:
        print(
            f"Completion-token usage available for {len(known_tokens)}/{len(successful)} "
            "successful responses; exact output-token throughput is unavailable."
        )
        if known_tokens:
            print(f"Reported completion tokens in covered responses={sum(known_tokens)}")
        print(f"Successful content chunks={sum(int(row['content_chunks']) for row in successful)}")
    print(f"Measurements saved to: {output_path}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default=os.environ.get("M8_BASE_URL", "http://127.0.0.1:8000"))
    parser.add_argument("--model", default=os.environ.get("M8_MODEL", ""))
    parser.add_argument("--mode", choices=["closed", "open", "smoke"], required=True)
    parser.add_argument("--duration", type=int, default=60, help="measurement window in seconds")
    parser.add_argument("--warmup", type=int, default=5, help="discarded warm-up requests")
    parser.add_argument("--concurrency", type=int, default=1, help="closed-loop clients")
    parser.add_argument("--rate", type=float, default=1.0, help="open-loop requests per second")
    parser.add_argument("--max-inflight", type=int, default=64, help="open-loop client concurrency ceiling")
    parser.add_argument("--max-tokens", type=int, default=128)
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--prompt-file", default="")
    parser.add_argument("--expect-status", type=int, default=200, help="expected HTTP status in smoke mode")
    parser.add_argument("--output", default="")
    args = parser.parse_args()

    if not args.model:
        parser.error("set M8_MODEL or pass --model to match the vLLM served model name")
    if args.mode != "smoke" and not args.output:
        parser.error("--output is required in closed and open modes")
    if args.duration < 1 or args.warmup < 0 or args.max_tokens < 1 or args.timeout < 1:
        parser.error("duration, max-tokens and timeout must be positive and warmup cannot be negative")
    if args.mode == "closed" and args.concurrency < 1:
        parser.error("closed-loop concurrency must be at least 1")
    if args.mode == "open" and (not math.isfinite(args.rate) or args.rate <= 0 or args.max_inflight < 1):
        parser.error("open-loop rate and max-inflight must be positive")

    prompt = "Compare the practical trade-offs between latency and throughput in a small inference service."
    if args.prompt_file:
        with open(args.prompt_file, encoding="utf-8") as prompt_file:
            prompt = prompt_file.read().strip()
    if not prompt:
        parser.error("prompt must not be empty")

    if args.mode == "smoke":
        result = request_once(args, prompt, "smoke", args.mode)
        passed = result["status"] == args.expect_status
        if args.expect_status == 200:
            passed = passed and not result["error"] and result["content_chunks"] > 0
        print(
            f"http={result['status']} expected={args.expect_status} "
            f"content_chunks={result['content_chunks']} passed={passed}"
        )
        return 0 if passed else 1

    os.makedirs(os.path.dirname(os.path.abspath(args.output)), exist_ok=True)
    with open(args.output, "w", newline="", encoding="utf-8") as handle:
        return run_load(args, prompt, handle)


def run_load(args, prompt, handle):
    records = []
    lock = threading.Lock()
    writer = csv.DictWriter(handle, fieldnames=FIELDS)
    writer.writeheader()
    handle.flush()

    def record(row):
        with lock:
            writer.writerow(row)
            handle.flush()
            records.append(row)

    for index in range(args.warmup):
        warmup_record = request_once(args, prompt, f"warmup-{index + 1}", args.mode, warmup=True)
        record(warmup_record)
        if warmup_record["status"] != 200 or warmup_record["error"]:
            print(f"Warm-up {index + 1} failed: {warmup_record['error']}", file=sys.stderr)

    start_epoch = time.time()
    start = time.monotonic()
    deadline = start + args.duration
    print(f"measurement_started_epoch={start_epoch:.6f}", flush=True)

    if args.mode == "closed":
        def worker(worker_id):
            count = 0
            while time.monotonic() < deadline:
                count += 1
                request_id = f"closed-{worker_id}-{count}"
                record(request_once(args, prompt, request_id, "closed"))

        with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as executor:
            futures = [executor.submit(worker, worker_id) for worker_id in range(args.concurrency)]
            for future in concurrent.futures.as_completed(futures):
                future.result()
    else:
        interval = 1.0 / args.rate
        next_request = start
        pending = set()
        scheduled_count = 0
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.max_inflight) as executor:
            while next_request < deadline:
                now = time.monotonic()
                completed = {future for future in pending if future.done()}
                for future in completed:
                    record(future.result())
                pending.difference_update(completed)

                if now >= next_request:
                    scheduled_count += 1
                    scheduled_epoch = start_epoch + (next_request - start)
                    if len(pending) < args.max_inflight:
                        future = executor.submit(
                            request_once,
                            args,
                            prompt,
                            f"open-{scheduled_count}",
                            "open",
                            False,
                            scheduled_epoch,
                        )
                        pending.add(future)
                    else:
                        record({
                            "request_id": f"open-{scheduled_count}",
                            "mode": "open",
                            "warmup": "false",
                            "scheduled_epoch": scheduled_epoch,
                            "started_epoch": "",
                            "finished_epoch": "",
                            "status": 0,
                            "ttft_ms": "",
                            "mean_inter_chunk_ms": "",
                            "completion_tokens": "",
                            "content_chunks": 0,
                            "total_ms": "",
                            "error": "client max-inflight reached before request dispatch",
                        })
                    next_request += interval
                else:
                    time.sleep(min(next_request - now, 0.05))

            for future in concurrent.futures.as_completed(pending):
                record(future.result())

    drain_seconds = max(0.0, time.monotonic() - deadline)
    summarize(records, args.duration, drain_seconds, args.mode, args.output, args.rate if args.mode == "open" else None)
    return 0 if any(row["warmup"] == "false" for row in records) else 1


if __name__ == "__main__":
    raise SystemExit(main())
