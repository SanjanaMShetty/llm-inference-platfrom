# M8 real-GPU evidence

This record summarizes the AWS EKS run completed on December 8–9, 2026. It used `Qwen/Qwen2.5-0.5B-Instruct` with vLLM on NVIDIA GPU nodes in `us-east-1`. The run showed that the platform can deploy and serve a real model, route requests through the gateway, autoscale, and complete rollouts. It also exposed latency and availability limits under load.

## Results

| Check | Result | Raw evidence |
|---|---|---|
| Direct and gateway benchmark | 16,221 requests scheduled across closed-loop concurrency 1/4/16/64 and open-loop rates 1/4/16/64 requests per second. 13,018 completed successfully, with exact completion-token usage; no HTTP 429/503 responses were recorded. The highest open-loop load did not complete all scheduled work. | [CSV files, summaries, and environment](raw/20261208T120236Z-rep1/) |
| KEDA stress ramp | At 64 requests/second and 512 output tokens for 90 seconds, 2,002 of 5,760 scheduled requests succeeded. At the first observed scale-out, desired replicas rose from one to two while queue depth was 15 and p95 TTFT was 2.36 seconds. The second replica became Ready about 411 seconds later. The 2-second scale-before-TTFT target was missed. | [Ramp config, request data, Prometheus samples, HPA and pod events](raw/m8-autoscale-targeted-20261209T050559Z/) |
| Gateway restart under load | 119 of 120 requests succeeded. Deployment Ready returned in 6.533 seconds; the first successful request after Ready arrived 1.115 seconds later. | [Request summary and timestamps](raw/rollout-m8-gateway-rollout-20261209T050936Z/) |
| Model rollout under load | Rollout completed in 80.542 seconds. 98 of 180 requests succeeded; 82 failed or were not dispatched, including 21 HTTP 429/503 responses. | [Request summary and timestamps](raw/rollout-m8-model-rollout-20261209T051645Z/) |
| Cloud cleanup | Terraform destroyed 47 resources. The teardown verifier reported no remaining tagged evidence resources in `us-east-1`; the separately tagged Terraform state bucket was intentionally retained. | [Teardown verification summary](raw/teardown-summary.txt) |

The initial broad autoscaling ramp is retained for transparency, but it is not used as the clean stress result because its load-client port-forward ended before the run completed. The [initial connection attempt](raw/m8-autoscale-20261209T045203Z/), [stepwise ramp with the interrupted final step](raw/m8-autoscale-20261209T045332Z/), and [targeted ramp](raw/m8-autoscale-targeted-20261209T050559Z/) are kept as separate records. The targeted ramp above is the stress result to cite.

The paired benchmark also has an [earlier partial attempt](raw/20261208T120059Z-rep/) and an [incomplete repeat](raw/20261208T122045Z-rep2/); the complete run used for the summary is [rep1](raw/20261208T120236Z-rep1/). An [earlier rollout attempt](raw/rollout-20261208T123749Z/) is retained but is not included in the model or gateway rollout results above.

Two [priority experiment snapshots](raw/priority-1796733279.json) and [priority wait-budget snapshots](raw/priority-1796733327.json) were captured during the cloud session. They are exploratory only: the first contains non-terminal requests, so these files do not establish the M7 priority acceptance criteria.

## What this run shows

- The service came up on real GPU infrastructure and answered real model requests through both direct and gateway paths.
- KEDA changed the desired replica count when demand increased.
- In this run, the autoscaler reacted after the TTFT target had already been exceeded, and GPU model startup took several minutes. The acceptance target was not met.
- The gateway recovered quickly from its restart. Model rollout completed but caused many failed or undispatched requests.
- The 64 requests/second stress run had a 65.2% error rate. It is evidence of overload under these conditions, not a dependable capacity limit.

## Limits and missing measurements

- This is one cloud run; it does not establish repeatability across multiple runs or GPU types.
- The environment capture for the paired benchmark did not record the vLLM image digest. Record it in a future run before making a pinned-image comparison.
- AWS billing cost and cost per million completion tokens were not measured. Do not infer them from the request throughput.
- The run does not prove that scaling will beat a 2-second TTFT target for other traffic shapes or model configurations.

## Reproduction

1. Provision and install the platform using [the M8 runbook](../../docs/M8.md).
2. Set `M8_BASE_URL` to the direct model Service origin, `M8_GATEWAY_URL` to the authenticated gateway origin, and `M8_MODEL` to the served model name. Export `M8_INTERACTIVE_API_KEY` and `M8_BATCH_API_KEY` in the shell.
3. Run `make m8-suite`. Defaults are five discarded warm-up requests, 60-second test windows, closed-loop concurrency 1/4/16/64, and open-loop arrival rates 1/4/16/64 requests per second.
4. Run `make m8-collect` to summarize requests and archive the evidence. Review all artifacts for secrets before publishing.
5. For rollouts, set the cluster context and interactive tenant key, then run `make m8-rollout-experiment`. Set `M8_ROLLOUT_RESOURCE=deployment/m8-llm-gateway` for the gateway case, or select the model/router deployment for those cases.
6. For a scale-out stress run, use the targeted ramp tooling and retain the request CSV, Prometheus range, HPA snapshots, pod events, image-pull timing, and Ready timestamp.

The harness records first-content latency, mean inter-chunk delay, HTTP failures, completion-token usage when supplied by the server, and content chunks. Inter-chunk timing approximates ITL only when the server emits one content chunk per token. p95 is shown only with at least 100 successful samples and p99 only with at least 1,000; smaller samples are marked unavailable.