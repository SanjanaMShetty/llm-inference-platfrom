# M4 autoscaling experiment

## Question

Does KEDA scale the fake inference service from the waiting-request, KV-cache,
and p95 TTFT signals, and does the extra replica become Ready before the sustained
load drives p95 TTFT past its configured target?

## Run

```bash
make m4-e2e M4_CLUSTER_NAME=llm-platform-m4
```

The command pins KEDA 2.21.0 and Prometheus 3.5.0, starts an isolated kind cluster
when needed, and sends two workload stages to the fake backend. The first stage
holds a small queue across KEDA polling intervals; the second stage sustains
overload. The test measures p95 TTFT with a 15-second Prometheus window after the
sustained stage has run for 15 seconds, so early-stage samples cannot trigger the
sustained-load acceptance check. It exits nonzero if a second replica is not Ready
before that sustained p95 TTFT measurement crosses its target.

The run writes `queue-replicas-ttft.csv`, a three-panel `queue-replicas-ttft.svg`,
replica-seconds/scale-event summary, InferenceService/scaler status, pod JSON,
and Kubernetes events here. CI uploads these files as the `m4-autoscaling-raw`
artifact. A local run leaves them in this directory for review. Capture
`hack/capture-env.sh` output alongside the CSV before marking any performance
claim measured.

## Results

No kind/KEDA ramp has been recorded in this checkout yet. Add the CI artifact or a
local run's raw files here after it passes, and record the elapsed second when the
second pod becomes Ready and the first p95 TTFT value reaches the target.

| Run | Environment | Second replica Ready | First p95 target crossing | Result |
|---|---|---:|---:|---|
| — | — | — | — | pending |

## What this does not show

The fake backend emits vLLM-shaped metrics but does not execute inference or use a
GPU. This run does not prove real-model TTFT, the relationship between KV-cache
usage and GPU memory, image/weight load time on a GPU node, utilization versus
queue depth, static-versus-autoscaled cost, or flapping under steady production
traffic. Capture those on pinned vLLM and hardware with at least three matched
autoscaled/static runs before updating `CLAIMS.md`.
