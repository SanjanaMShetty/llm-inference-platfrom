# LLM inference platform

A Kubernetes-native platform for serving LLMs: a Go operator, a multi-tenant Go
gateway, and the production AI stack (vLLM, KEDA, DRA, llm-d) wired together and
measured. See the milestone documentation for the delivery sequence.

**Status:** M6 DRA is merged; M7 priority and flow-control implementation is in progress.
The current operator supports `InferenceService` reconciliation and a persistent
model cache using a preloader. The fake OpenAI-compatible SSE backend remains a
test double; it does not load real model weights.

## Quick start (no GPU needed)

```bash
make check          # gofmt check, go vet, tests with -race
make build          # builds fakebackend, ttftprobe, operator, and preloader
make run-fake       # fake backend on :8000
```

To install the operator and its CRD to kind with Helm, see [docs/M3.md](docs/M3.md).
For KEDA-driven autoscaling on queue depth, KV-cache, and p95 TTFT, see [docs/M4.md](docs/M4.md).
For llm-d priority routing and the fake-backend flow-control experiment, see [docs/M7.md](docs/M7.md).
The chart supports an optional Prometheus Operator ServiceMonitor and alert rules.

Run `make help` for every target. Milestone notes are in [docs/M0.md](docs/M0.md),
[docs/M3.md](docs/M3.md), [docs/M4.md](docs/M4.md), [docs/M6.md](docs/M6.md),
and [docs/M7.md](docs/M7.md).
