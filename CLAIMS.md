# Claims ledger

Every claim made in the README, a blog post, or an interview must appear here with
the experiment that backs it. Delete claims you cannot back. Status is one of:
`planned`, `measured`, `dropped`.

| ID | Claim | Experiment | Status | Raw data |
|----|-------|------------|--------|----------|
| C-001 | The fake backend's median TTFT and decode rate match its configuration within 25% | [M0 fake backend](experiments/m0-fakebackend-validation/README.md) | measured | [Run notes and samples](experiments/m0-fakebackend-validation/README.md) |
| C-002 | A client disconnect releases the backend slot and is counted | `internal/fakebackend` tests + [M0 fake backend](experiments/m0-fakebackend-validation/README.md) | measured | [Backend tests](internal/fakebackend/server_test.go) |
| C-003 | The waiting gauge rises when concurrency exceeds the configured limit | [M0 fake backend](experiments/m0-fakebackend-validation/README.md) | measured | [Run notes and samples](experiments/m0-fakebackend-validation/README.md) |
| C-201 | After the first replica populates the cache, later replicas fetch zero bytes | experiments/m2-model-cache | measured | raw/coldwarm.csv, raw/e2e.txt |
| C-202 | Three replicas starting together on an empty cache produce exactly one downloader | experiments/m2-model-cache | measured | raw/e2e.txt |
| C-203 | A truncated file is repaired by fetching only that file; a flipped byte is caught by Checksum but not Size mode | experiments/m2-model-cache | measured | raw/e2e.txt |
| C-204 | A warm start needs no network access to the origin | experiments/m2-model-cache | measured | raw/unit-tests.txt |
| C-205 | Scaling from one to three replicas with a shared cache is 2.53x faster at 512 MiB and 6.38x at 2 GiB than ephemeral downloads | experiments/m2-model-cache | measured | raw/coldwarm.csv |
| C-206 | The cache condition reports Empty, Populating, Ready and Failed from the newest pod's preloader | experiments/m2-model-cache | measured | raw/full-tests.txt, raw/e2e.txt |
| C-301 | The M3 Helm chart installs the operator and CRD, reconciles a sample to Ready, exports its phase metric, and removes release-owned runtime resources on uninstall | experiments/m3-packaging-observability | measured | raw/e2e.txt, raw/environment.txt |
| C-401 | Under a staged synthetic ramp, a new replica becomes Ready before p95 TTFT crosses its configured target | `experiments/m4-autoscaling` | planned | |
| C-402 | The operator reports KEDA absence and unsupported backend metrics without resetting the Deployment below `minReplicas` | `experiments/m4-autoscaling`; `TestReconcileWithoutKEDAKeepsMinimumReplicasAndReportsMissingDependency`; `TestBackendWithoutMetricsStaysAtMinimumAndReportsReason` | planned | |
| C-501 | The gateway enforces tenant cache and quota isolation in local tests; separate local load-sweep results are recorded, but the paired overhead experiment is invalid | [M5 gateway validation](experiments/m5-gateway-validation/README.md) | measured | [Evidence correction and load sweep](experiments/m5-gateway-validation/README.md), [gateway tests](internal/gateway/server_test.go) |
| C-701 | Under a saturated shared pool, a higher-priority request completes before queued lower-priority requests, and expired low-priority work receives 429/timeout while high-priority work is served | `experiments/m7-priority-flow-control` | planned | |
| C-702 | At equal priority, llm-d fairness gives two tenant flows comparable served counts under the same burst | `experiments/m7-priority-flow-control` | planned | |
| C-801 | A tagged AWS EKS GPU evidence environment was provisioned, exercised, destroyed, and verified with zero tagged evidence resources remaining | [M8 real-GPU evidence](experiments/m8-cloud-gpu/README.md) | measured | [Teardown verification](experiments/m8-cloud-gpu/raw/teardown-summary.txt) |
| C-802 | One real-GPU run recorded throughput, TTFT, and inter-chunk latency across configured load levels, retaining incomplete and failed requests | [M8 real-GPU evidence](experiments/m8-cloud-gpu/README.md) | measured | [Benchmark CSVs and summaries](experiments/m8-cloud-gpu/raw/20261208T120236Z-rep1/) |

## Rules

1. Write the claim first, then design the experiment.
2. Link raw data and the exact command that produced it.
3. State the environment (`hack/capture-env.sh`) next to every number.
4. Report ranges and run counts, not a single best run.
5. A null result ("no measurable difference") is a valid, publishable finding.
