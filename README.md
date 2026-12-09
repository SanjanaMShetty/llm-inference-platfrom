# LLM Inference Platform

A Kubernetes-native LLM serving platform built in Go. An operator turns an `InferenceService` into model workloads, model-weight caching, KEDA autoscaling, device claims, and llm-d routing configuration. A separate gateway authenticates tenants, enforces shared Redis admission limits, and relays streaming responses. The project focuses on the engineering around inference: ownership, isolation, scheduling, failure handling, and reproducible evidence.

**Current status:** core platform and local validation are implemented. A real-GPU AWS EKS evidence run has completed; results and limits are summarized below and linked to the raw records. The cloud resources were destroyed and teardown was verified.

## Use cases

- **Shared internal AI services:** give teams separate API keys, model permissions, quotas, and answer caches.
- **Sensitive workloads:** route classified requests only to approved backends and refuse requests when none qualify.
- **Interactive and batch traffic:** configure higher priority for user-facing requests and bounded waits for background work.
- **Variable inference demand:** scale model replicas using queue, KV-cache, and latency signals when capacity is available.
- **Model deployment and updates:** manage weight caching, device requirements, readiness, and rollout status through Kubernetes.
- **Platform evaluation:** reproduce serving, isolation, scheduling, and recovery experiments before collecting real-GPU evidence.

These are intended applications of the platform, not completed end-user products or production guarantees.

## Architecture

```mermaid
flowchart TB
    subgraph Control["Control plane"]
        YAML["InferenceService YAML"] --> API["Kubernetes API · schema and CEL validation"]
        API --> Operator["Go operator"]
        Operator --> Workload["Deployment + Service"]
        Operator --> Cache["PVC + model preloader"]
        Operator --> Claims["DRA claim templates / existing shared claim"]
        Operator --> Pool["InferencePool + priority objective"]
        Operator --> Scaler["KEDA ScaledObject"]
    end

    subgraph Requests["Request path"]
        Client["Client + API key"] --> Gateway["Go gateway · tenant policy + backend selection"]
        Gateway <--> Redis["Redis · admission leases + exact-answer cache + ledger"]
        Gateway --> Router["llm-d proxy + endpoint picker"]
        Router --> Backend["Model replicas · vLLM / fake backend"]
        Backend -->|"SSE chunks"| Gateway
        Gateway -->|"SSE chunks"| Client
    end

    Workload -.-> Backend
    Cache -.-> Backend
    Claims -.-> Backend
    Pool -.-> Router
    Backend -->|"queue / KV cache / TTFT"| Prometheus["Prometheus"]
    Prometheus --> Scaler
    Scaler --> HPA["HPA"]
    HPA -->|"replica count"| Workload
```

The gateway chooses an eligible configured backend; llm-d selects an endpoint inside its pool. The operator is not in the per-request path. A standalone fake backend runs without Kubernetes, Redis, or llm-d.

## Quick start: no GPU or cloud account

Use Linux or WSL2, Git, Go **1.26 or newer**, and curl. Run the commands from the repository root. Initial builds download Go dependencies.

```bash
git clone https://github.com/SanjanaMShetty/llm-inference-platfrom.git
cd llm-inference-platfrom
```

**Terminal A — start a controllable streaming backend:**

```bash
go run ./cmd/fakebackend -addr 127.0.0.1:8000
```

**Terminal B — send a request:**

```bash
curl --fail-with-body --no-buffer http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"fake-llm","stream":true,"max_tokens":8,"messages":[{"role":"user","content":"Hello"}]}'
```

Expect `data:` events followed by `data: [DONE]`. This is deterministic test output, not generated model intelligence. Stop the server with **Ctrl+C**.

**Check tenant isolation without installing Redis:**

```bash
go test -race -count=1 -v ./internal/gateway \
  -run 'TestTenantCacheIsolationAndPrefixSalt|TestQuotaAndRateLimitAreTenantScoped|TestRestrictedRequestDoesNotFallback|TestDisconnectedRequestReleasesReservation'
```

These tests use local HTTP fixtures and an in-process Redis test server. They check separate tenant caches and limits, refusal to downgrade restricted requests, and cleanup after disconnects. See the [gateway guide](docs/m5/README.md) for running a standalone gateway with Redis.

### Kubernetes demo

Also install Docker with a running daemon, kind, kubectl, Helm, Bash, and Make. Use an unused cluster name; the script can reuse an existing cluster and should not be pointed at one containing your work.

```bash
make m3-e2e CLUSTER_NAME=llm-platform-readme-demo
```

This builds the images, creates a disposable Kind cluster, installs the Helm chart, applies the fake service, waits for `Ready`, checks its exported phase metric, and uninstalls the release. It deletes the cluster if it created it. Expect:

```text
M3 Helm kind E2E passed: chart install, Ready reconcile, custom metrics, clean uninstall, CRD retained.
```

During the uninstall check, the CRD is retained intentionally; deleting the disposable cluster removes it afterward. For interactive YAML changes, follow the [operator walkthrough](docs/M1.md). For saturated interactive/batch traffic, use the [llm-d priority demo](deploy/m7/README.md).

## Results and evidence

Results belong to the recorded source revision and environment, not every subsequent commit. Claim status is tracked in [CLAIMS.md](CLAIMS.md).

| Area | Supported result | Conditions and evidence |
|---|---|---|
| Fake streaming backend · C-001–003 | Timing, streaming termination, and concurrency/queue behavior validated locally | [M0 record and embedded timing samples](experiments/m0-fakebackend-validation/README.md); [backend tests](internal/fakebackend/server_test.go). Some host metadata was not captured. |
| Shared weight cache · C-201–206 | Median scale-out to three replicas was **2.53× faster at 512 MiB** and **6.38× at 2 GiB** than per-pod downloads; added warm replicas fetched no bytes | Five runs per size/mode, synthetic source throttled to 64 MiB/s per pod, Kind node-local storage. [Raw CSV](experiments/m2-model-cache/raw/coldwarm.csv), [environment](experiments/m2-model-cache/environment.txt), [conditions and limitations](experiments/m2-model-cache/README.md). |
| Helm lifecycle · C-301 | Install, Ready reconcile, metrics, and runtime-resource uninstall recorded | [Raw run](experiments/m3-packaging-observability/raw/e2e.txt) and [environment](experiments/m3-packaging-observability/raw/environment.txt). |
| Tenant gateway · C-501 | Functional cache/quota isolation tests and separate local load-sweep reports are available | [Gateway tests](internal/gateway/server_test.go), [Redis lease tests](internal/gateway/redis_test.go), [M5 record](experiments/m5-gateway-validation/README.md). The old paired overhead experiment is invalid: its gateway arm returned only 429 responses. No overhead improvement is claimed. |
| DRA | Local example-driver acceptance checks are recorded; no real GPU result | [M6 validation record](experiments/m6-dra/README.md). Full raw scenario logs are not committed alongside this record. |
| KEDA and llm-d priority/fairness | Implemented with test/experiment scripts; published quantitative claims remain pending | [M4 experiment](experiments/m4-autoscaling/README.md), [M7 experiment](experiments/m7-priority-flow-control/README.md). C-401/402 and C-701/702 remain planned in the ledger. |
| Real-GPU cloud evidence · C-801/802 | AWS EKS deployment, real vLLM serving, gateway benchmark, KEDA ramp, rollouts, and verified teardown recorded. The 2-second scale-before-TTFT target was missed, and the model rollout/high-load run had substantial request failures. | [M8 results and raw artifacts](experiments/m8-cloud-gpu/README.md). |

### Real-GPU cloud run (Dec 8–9, 2026)

We deployed the platform on AWS EKS and served `Qwen/Qwen2.5-0.5B-Instruct` with vLLM on NVIDIA GPUs. The run verified that the platform could deploy and serve a real model, route requests through the gateway, scale with KEDA, and complete rollouts. It also showed where latency and availability need work:

| Check | What happened |
|---|---|
| Direct and gateway benchmark | 13,018 of 16,221 scheduled requests completed across the measured load levels. The successful requests returned exact token usage; no HTTP 429/503 responses were recorded. The highest open-loop load did not complete all scheduled requests. |
| KEDA scale-out | KEDA increased the desired replicas from one to two. At the first observed scale-out, the queue was 15 and p95 TTFT was already 2.36 seconds, above the 2-second target. The new model replica took about 411 seconds to become Ready. This target was not met. |
| Gateway restart under load | 119 of 120 requests succeeded. The gateway became Ready again in about 6.5 seconds. |
| Model rollout under load | The rollout completed in about 80.5 seconds; 98 of 180 requests succeeded and 82 failed or were not dispatched. |
| Cleanup | Terraform destroyed 47 resources, and the teardown check found no remaining tagged evidence resources. The separate Terraform state bucket was retained. |

The autoscaling stress run offered 64 requests/second with 512 output tokens for 90 seconds: 2,002 of 5,760 scheduled requests succeeded. The high error rate means this run does not establish a reliable maximum-capacity figure. These are measurements from this run, not service guarantees. The benchmark environment capture did not record the vLLM image digest, and AWS billing cost was not measured.

Raw records and conditions: [benchmark run](experiments/m8-cloud-gpu/raw/20261208T120236Z-rep1/), [targeted KEDA ramp](experiments/m8-cloud-gpu/raw/m8-autoscale-targeted-20261209T050559Z/), [gateway rollout](experiments/m8-cloud-gpu/raw/rollout-m8-gateway-rollout-20261209T050936Z/), and [model rollout](experiments/m8-cloud-gpu/raw/rollout-m8-model-rollout-20261209T051645Z/). The [M8 evidence record](experiments/m8-cloud-gpu/README.md) explains the results in more detail.
## What this does not prove

- The project serves existing models; it does not train models or measure their answer quality.
- Fake-backend timings and example-driver allocations do not establish real vLLM throughput, GPU utilization, GPU memory isolation, or cloud cost.
- The weight-cache results measure synthetic file distribution. The fake backend does not load those files as model weights; multi-node shared storage and real model-load benefits still need measurement.
- Gateway tests establish specific policy and cleanup behaviors, not complete tenant security. Prefix salting is implemented, but elimination of a real timing side channel has not been demonstrated.
- The gateway ledger's request cost is an approximation, not billing-grade attribution across overlapping tenants.
- Priority configuration and a ready endpoint picker do not prove fairness or a latency SLO. Those require retained experiments under contention.
- Two ready GPU replicas are needed for a meaningful multi-replica routing comparison. A single-GPU run cannot establish scale-out behavior.
- Terraform validation is not cloud deployment evidence. Budget alerts and TTL tags do not automatically destroy resources.

## Implemented capabilities

| Component | Behavior |
|---|---|
| Operator | CRD/CEL admission, owned-resource reconciliation with server-side apply, observed status and scheduler reasons; replica ownership handed to the autoscaler when enabled |
| Model cache | Shared or ephemeral storage, preloader coordination, atomic publication, size/checksum verification, repair of damaged files |
| Autoscaling | KEDA triggers for waiting requests, KV-cache usage, and p95 TTFT; scale-up pacing and load-time-based scale-down stabilization; explicit missing-dependency status |
| Gateway | API-key identity, allowed-model/classification checks, capability and latency filters, cost ordering, Redis-backed rate/concurrency/output-token admission |
| Caching and streaming | Tenant-scoped exact non-streaming answer cache; server-derived prefix salt for supporting backends; framed SSE validation, first-content timing, and cancellation cleanup |
| Device allocation | Dedicated DRA claim templates or a pre-created shared claim; Restricted shared claims rejected; allocation reported in status; Recreate rollout for device-holding workloads |
| Priority | InferencePool/objective creation, trusted priority/fairness headers, bounded queue wait, and readiness reporting for optional llm-d integration |
| Cloud tooling | Terraform EKS/network/node groups/ECR, manual plan/apply workflow, matched benchmark sweeps, metrics capture, rollout-under-load checks, evidence archive, teardown verification |

Backend profiles exist for fake, vLLM, and Ollama. Support is not identical: Ollama has no assumed autoscaling metrics contract, and the profile does not automatically pull a model. Real vLLM behavior must be checked against its pinned image and model.

## Validation

```bash
# Go unit tests with race detection; envtest cases are skipped here.
make test-unit

# Formatting, vet, and race-enabled tests with a real local API server.
# Downloads envtest binaries; no Kind cluster or GPU required.
make check ENVTEST_K8S_VERSION=1.35.0

# Chart and benchmark-tool checks.
make chart-lint
python3 -m unittest discover -s hack -p test_m8_security.py
```

Envtest exercises API validation and controller behavior; it does not run kubelets or a scheduler. Kind scenarios cover those integration boundaries. CI also checks generated manifests, builds/scans images, runs Helm and KEDA Kind scenarios, and validates Terraform. See [the workflow](.github/workflows/ci.yml).

## Milestones and code map

| Stage | Scope | Where to look |
|---|---|---|
| M0 | Controlled OpenAI-compatible test backend | [Backend](internal/fakebackend/), [validation](experiments/m0-fakebackend-validation/README.md) |
| M1 | Kubernetes operator and admission | [API](api/v1alpha1/inferenceservice_types.go), [controller](internal/controller/), [walkthrough](docs/M1.md) |
| M2 | Model-weight distribution and cache | [Cache](internal/modelcache/), [preloader](cmd/preloader/), [storage decisions](docs/model-cache-storage.md) |
| M3 | Helm packaging and observability | [Chart](charts/llm-inference-platform/), [guide](docs/M3.md) |
| M4 | Inference-signal autoscaling | [Autoscaler](internal/controller/autoscaler.go), [guide](docs/M4.md) |
| M5 | Multi-tenant gateway | [Gateway](internal/gateway/), [guide](docs/m5/README.md) |
| M6 | Dynamic Resource Allocation | [DRA templates](internal/controller/dra_templates.go), [guide](docs/M6.md) |
| M7 | llm-d priority and flow control | [Priority controller](internal/controller/priority.go), [deployment guide](deploy/m7/README.md) |
| M8 | AWS EKS real-GPU evidence run completed; results and limitations documented | [Terraform](infra/terraform/), [runbook](docs/M8.md), [evidence](experiments/m8-cloud-gpu/README.md) |
| M9 | Portfolio documentation in progress | This README, [claims](CLAIMS.md), [experiment index](experiments/README.md); demo recording and remaining articles are not complete |

Earlier milestone guides retain historical setup notes. Use the current source, test commands above, and linked experiment records when assessing the present implementation.

## Decision records

- [ADR 0001: a fake backend for repeatable tests](docs/adr/0001-fake-openai-backend.md)
- [ADR 0002: CEL validation at admission](docs/adr/0002-cel-validation-in-the-crd.md)
- [ADR 0003: server-side apply and replica ownership](docs/adr/0003-server-side-apply-and-replica-ownership.md)
- [ADR 0004: status reports observed state](docs/adr/0004-status-reports-observed-state.md)
- [ADR 0005: shared model-weight cache](docs/adr/0005-model-weight-cache.md)
- [ADR 0008: infrastructure and application deployment boundaries](docs/adr/0008-cloud-infrastructure-boundary.md)

## Reference

The [lake-of-dreams/llm-inference-platform](https://github.com/lake-of-dreams/llm-inference-platform) repository was a design reference. This repository records its own implementation choices, experiments, and limitations.
