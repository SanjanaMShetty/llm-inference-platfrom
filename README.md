# LLM inference platform

A Kubernetes platform for serving language models. A Go operator turns an
InferenceService into a model deployment, connects it to KEDA autoscaling and
GPU device claims, and exposes its rollout state. An authenticated Go gateway
uses Redis for tenant quotas and routes streaming requests through llm-d.

## Architecture

```mermaid
flowchart LR
    Client["Client"] -->|API key and request| Gateway["Go gateway"]
    Gateway -->|Tenant quotas and answer cache| Redis["Redis"]
    Gateway --> Router["llm-d router"]
    Router -->|Streams model output| Server["vLLM or fake backend"]
    Spec["InferenceService YAML"] --> Operator["Go operator"]
    Operator -->|Deploys and reports status| Server
    Operator -->|Creates device claims| DRA["Kubernetes DRA"]
    Operator -->|Creates pool and objectives| Router
    Server -->|Queue, KV cache, TTFT| Prometheus
    Prometheus --> KEDA
    KEDA -->|Changes replica count| Server
```

## Laptop quick start

From the repository root, with Go available:

```bash
make check
go test -v ./internal/gateway -run 'TestTenantCacheIsolationAndPrefixSalt|TestQuotaAndRateLimitAreTenantScoped'
```

The gateway checks use two API keys, an in-process Redis fixture, and a local
model fixture. For the Kubernetes demo, install Docker, kind, kubectl, Helm, and
curl, then run:

```bash
make m3-e2e CLUSTER_NAME=llm-platform-demo
```

The script installs the operator in Kind, applies the fake InferenceService,
waits for Ready, checks its Prometheus phase metric, and cleans up the demo.
Follow the [priority and fairness setup](deploy/m7/README.md) to send interactive
and batch requests through llm-d on a laptop.

## Results and evidence

| Area | Result | Evidence |
|---|---|---|
| Fake backend | Configured first-token and decode timing verified locally and in Kind | [Run details and samples](experiments/m0-fakebackend-validation/README.md#timing-measurements) |
| Model weight cache | Shared warm starts reused the downloaded files | [Raw cache data](experiments/m2-model-cache/raw/coldwarm.csv) and [conditions](experiments/m2-model-cache/README.md) |
| Helm packaging | Kind install, Ready reconcile, metrics, and uninstall verified | [Raw run](experiments/m3-packaging-observability/raw/e2e.txt) and [environment](experiments/m3-packaging-observability/raw/environment.txt) |
| Tenant gateway | Local cache and quota behavior plus a reported fake-backend latency sweep | [Local conditions](experiments/m5-gateway-validation/README.md) and [raw latency results](experiments/m5-gateway-validation/raw/latency-summary.csv) |
| AWS GPU run | Planned | [M8 runbook](docs/M8.md) and [evidence record](experiments/m8-cloud-gpu/README.md) |

See [CLAIMS.md](CLAIMS.md) for claim status and the [experiment index](experiments/README.md)
for the additional autoscaling, DRA, and priority scenarios.

## What this does not prove

Fake-backend timings describe an intentionally controlled workload. The AWS run
will supply evidence for the pinned model, hardware, workload, and endpoint
configuration it actually exercises. Multi-GPU routing comparisons require
multiple GPU replicas and their own measurements.

## Decision records

- [Fake backend for repeatable tests](docs/adr/0001-fake-openai-backend.md)
- [CEL validation at admission](docs/adr/0002-cel-validation-in-the-crd.md)
- [Server-side apply and replica ownership](docs/adr/0003-server-side-apply-and-replica-ownership.md)
- [Status reports observed state](docs/adr/0004-status-reports-observed-state.md)
- [Shared model weight cache](docs/adr/0005-model-weight-cache.md)
- [Cloud infrastructure boundary](docs/adr/0008-cloud-infrastructure-boundary.md)
