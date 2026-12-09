# M5 Gateway Validation

This experiment records local functional validation and gateway performance measurements for M5. Raw Vegeta reports and resource samples are in [raw/](raw/).

## Scope and environment

- Host: WSL2 on the developer laptop; results are local-development evidence, not a cloud or GPU benchmark.
- Gateway: Go process on port 18080.
- Backend: the project's fake OpenAI-compatible backend on port 18000, configured with zero first-token delay, zero token pacing, and concurrency 128.
- Admission store: Redis 7 in a local Docker container on port 16379.
- Benchmark request: streaming chat completion, max_tokens 8; the fake backend does not run model inference or use a GPU.
- Tenant policy during the capacity sweep: 60,000 requests/minute and 128 concurrent reservations.

The fake backend is intentional for measuring gateway overhead: it keeps model compute out of the comparison. It cannot provide evidence about vLLM throughput, GPU utilization, prefix-cache timing, or cloud cost.

## Functional validation

The following commands passed after the M5 gateway changes:

    go test ./...
    go test -race ./...
    go vet ./...
    go build ./...

Gateway behavior covered by tests includes tenant-isolated answer caching and prefix salts, rate/concurrency/quota isolation, restricted-model no-fallback routing, Redis fail-closed behavior, backend identity and freshness checks, bounded cache TTL, SSE terminal-event validation and first-token timing, and reservation release on disconnect/cancellation. The disconnect test also verifies that the backend request is canceled. The race detector passed.

## Matched gateway overhead — invalid comparison

Evidence review on 2026-12-08 found that the previous summary incorrectly stated
that both arms succeeded. The retained raw reports show:

| Arm | Requests per run | Runs | HTTP outcomes |
|---|---:|---:|---|
| Direct | 200 | 3 | All 200 responses |
| Gateway | 200 | 3 | All 429 responses |

See [latency-summary.csv](raw/latency-summary.csv) and the individual
[gateway-1](raw/gateway-1.json), [gateway-2](raw/gateway-2.json), and
[gateway-3](raw/gateway-3.json) reports. The raw data are preserved unchanged.
The previous sub-millisecond added-latency table compared successful inference
with rejected requests and must not be used as gateway-overhead evidence.
The rejection cause is not established by these saved reports.

Rerun matched alternating windows with verified tenant budgets and clean,
dedicated admission state. Retain HTTP outcomes and successful sample counts
before calculating overhead. Report p95 only with at least 100 successful samples
and p99 only with at least 1,000 per comparison arm/window. This correction does
not invalidate the separate functional tests or clean-rate sweep below, but that
short sweep still does not establish sustained capacity.

## Sustainable-rate interval

A clean Redis database was used for one 3-second gateway load sweep at each rate, using the request shape in raw/gateway.targets. Its example authorization value is redacted. The benchmark script provides the configured key through a temporary targets file. The last rate with all HTTP 200 responses was 700 requests/second (2,100 requests, p95 48.287 ms). The first failing rate was 1,000 requests/second (3,000 requests; 2,876 HTTP 200 and 124 HTTP 429; p95 320.215 ms). Report the observed knee as **700–1,000 requests/second** on this setup. At 1,500 requests/second, 5.2% succeeded; at 2,000 requests/second, all requests received 429 responses.

This short sweep identifies a range under the configured tenant policy and local host limits. It does not establish sustained production capacity. Each rate's raw report is retained as raw/clean-rate-*.json and .bin.

## Gateway process resources

Samples were collected from the gateway process during 5-second load runs. CPU percentage can exceed 100% because it is process CPU across cores. RSS is resident memory of the gateway process; it excludes Redis, the backend, and the operating system.

| Offered rate | Mean CPU | p95 CPU | Peak CPU | Mean RSS | Peak RSS |
|---:|---:|---:|---:|---:|---:|
| 100 RPS | 13.3% | 16.0% | 23.9% | 28.0 MiB | 28.9 MiB |
| 500 RPS | 56.9% | 75.8% | 87.7% | 27.3 MiB | 27.6 MiB |
| 700 RPS | 87.4% | 122.4% | 205.9% | 28.8 MiB | 29.4 MiB |

Raw samples are raw/resource-{100,500,700}.csv. These are brief local process samples, not container or cluster resource limits.

## Not measured in this local run

- Noisy-neighbour A/B comparison with tenant quotas off and on.
- Prefix-cache timing side-channel with a real backend that applies the gateway-provided salt. The fake backend does not implement a prefix cache, so such a test would be misleading.
- Separate Redis admission round-trip latency and slow-Redis behavior. Redis-down fail-closed behavior is covered by functional tests.
- Gateway-pod termination during an active stream and post-TTL reservation leak counting in a cluster.
- Real model-server/GPU throughput, GPU utilization, cloud cost attribution, or deployment measurements.

These require an actual cache-aware model server and/or a cluster/cloud environment. They should be reported as a later hardware validation run; the current local results must not be described as vLLM or GPU evidence.
