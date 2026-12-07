# M8 real GPU evidence

This experiment is planned. The fake backend and kind runs are not GPU evidence. Run only after the AWS environment, NVIDIA DRA/device enablement, vLLM image/model, platform add-ons, and endpoint are configured.

## Reproduction

1. Provision and install the platform using docs/M8.md.
2. Set M8_BASE_URL to the direct model Service origin, M8_GATEWAY_URL to the authenticated gateway origin, and M8_MODEL to the served model name. Export M8_INTERACTIVE_API_KEY and M8_BATCH_API_KEY in the shell. The paired suite checks that anonymous gateway requests get HTTP 401 and that both tenant keys complete a stream. It then uses the interactive key for the timed gateway windows.
3. Run make m8-suite. Defaults are five discarded warm-up requests, 60-second test windows, closed-loop concurrency 1/4/16/64, and open-loop arrival rates 1/4/16/64 requests per second. Override with M8_DURATION_SECONDS, M8_WARMUP_REQUESTS, M8_CLOSED_CONCURRENCY, M8_OPEN_RATES, and M8_MAX_TOKENS.
4. Run make m8-collect to summarize requests, report exact completion-token coverage, and create a tar.gz archive. Review the CSV files, load-window index, environment manifest, Prometheus capture, smoke output, summary and archive for secrets before publishing evidence. The path column identifies each load window as direct or gateway. If available, GPU utilization is captured along with vLLM queue metrics.

5. For a rollout measurement, export the cluster context and interactive tenant key, then run make m8-rollout-experiment. A separate Pod sends requests to the gateway Service across model, gateway, or router restarts. Set M8_ROLLOUT_RESOURCE=deployment/m8-llm-gateway for the Go gateway case. It writes rollout-requests.csv, rollout-times.txt, rollout-summary.txt, and the benchmark log under the run directory. Set M8_ROLLOUT_RESOURCE to deployment/llm-d-router-proxy or deployment/llm-d-router-epp to measure a router rollout.

The harness uses streaming OpenAI-compatible requests. It records first-content latency, mean inter-chunk delay, HTTP failures/rejections, completion-token usage when the server returns it, and content chunks. The inter-chunk measurement approximates ITL only when the server emits one content chunk per token. If usage is missing, the harness reports chunk counts and does not claim exact output-token throughput. p95 is shown only with at least 100 successful request samples, and p99 only with at least 1,000; smaller samples are marked unavailable.

## Results

| Request path | Mode | Offered concurrency/rate | Requests | Error rate | TTFT p50/p95 | Mean inter-chunk p50/p95 | Output tokens/s | Notes |
|------|------|---------------------------|----------|------------|--------------|--------------------------|-----------------|-------|
| Direct | Closed loop | | | | | | | |
| Direct | Open loop | | | | | | | |
| Gateway + llm-d | Closed loop | | | | | | | |
| Gateway + llm-d | Open loop | | | | | | | |

Record model, image digest, GPU/driver, Kubernetes version, DRA driver/device class, replica count, prompt, output length, warm-up count, exact command, and run date. Keep matched runs and retain failed/saturated results.

## Cloud and cost evidence

| Measurement | Result |
|-------------|--------|
| Terraform apply to GPU node Ready | |
| Benchmark runtime | |
| Teardown duration | |
| Tagged resources remaining | |
| Cost estimate and method | |
| Cost per million completion tokens | |

State whether rates are list-price estimates or billing measurements. Raw CSV and the environment manifest are the source of truth.