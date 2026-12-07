# M7 priority and flow control

M7 adds an optional llm-d integration. The base operator and gateway continue to run when llm-d CRDs are absent; a configured priority is retained in `spec` and reported as `PriorityApplied=False` until the APIs and a ready endpoint picker are available.

## API and routing behavior

`InferenceService.spec.priority` is an optional integer from -1000 through 1000. A higher value means higher service priority when its pool is saturated. For each service, the operator creates an `InferencePool` (`inference.networking.k8s.io/v1`) selecting the service's pods and an `InferenceObjective` (`llm-d.ai/v1`) when priority is set. The generated objective references that pool by `poolRefs`.

The gateway can select an objective through trusted tenant configuration (`tenants.<tenant>.inferenceObjective`); when absent, it can use the backend's configured `inferenceObjective`. It always replaces the fairness header with the tenant identity resolved from the API key. Caller-supplied objective and fairness headers are ignored. `gateway_requirements.maxWaitMs` is validated to 0–300000 and translated to llm-d's `x-llm-d-inference-ttl` header.

`PriorityApplied=True` means both CRDs are served, the objective has been applied, and the configured same-namespace EPP Service has a ready endpoint. It does not inspect the router's runtime config. The shipped router values enable `flowControl`; keep that values file with the release.

## Local fake-backend setup (no GPU)

Use a Kubernetes cluster with DRA-capable version requirements already met for M6. Install the pinned APIs and router before creating the sample service:

```bash
kubectl apply --server-side -f https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/v1.6.2/manifests.yaml
for crd in inferenceobjectives inferencemodelrewrites; do
  kubectl apply --server-side -f "https://raw.githubusercontent.com/llm-d/llm-d-router/v1.1.0/config/crd/bases/llm-d.ai_${crd}.yaml"
done
kubectl wait --for=condition=Established --timeout=60s \
  crd/inferencepools.inference.networking.k8s.io \
  crd/inferenceobjectives.llm-d.ai crd/inferencemodelrewrites.llm-d.ai
```

Create the namespace, deploy the router, then apply the service. The operator must be running with the M7 RBAC and the default `--endpoint-picker-service=llm-d-router-epp` setting. The router and InferenceService must be in the same namespace because the current `InferencePool.endpointPickerRef` is a same-namespace Service reference.

```bash
kubectl create namespace m7 --dry-run=client -o yaml | kubectl apply -f -
helm upgrade --install llm-d-router \
  oci://ghcr.io/llm-d/charts/llm-d-router-standalone \
  --version v1.1.0 -n m7 -f deploy/m7/router-values.yaml
kubectl apply -f config/samples/inferenceservice_priority.yaml
kubectl apply -f deploy/m7/experiment-objectives.yaml
kubectl -n m7 wait --for=condition=Available deployment/demo-fake --timeout=180s
kubectl -n m7 wait --for=jsonpath='{.status.conditions[?(@.type=="PriorityApplied")].status}'=True \
  inferenceservice/demo-fake --timeout=120s
```

The two experiment objectives share `demo-fake`'s pool: `interactive` is priority 100 and `batch` is priority 0. The `llm-d-router` release creates `llm-d-router-proxy` on port 8081. Forward it locally and run the experiment:

```bash
kubectl -n m7 port-forward service/llm-d-router-proxy 8081:8081
```

In another shell:

```bash
M7_PROXY_URL=http://127.0.0.1:8081 bash hack/m7-priority.sh
```

The test submits a burst of low-priority work with a 400 ms queue TTL, then one interactive request with a 10 s TTL. It expects the in-flight low-priority request may finish first, the interactive request to be served before other queued low-priority work, and at least one queued low-priority request to be rejected (429/504) at its wait budget. The run is synthetic and verifies control flow, not GPU performance.

Run the equal-priority fairness comparison against the same proxy and pool:

```bash
M7_PROXY_URL=http://127.0.0.1:8081 bash hack/m7-fairness.sh
```

This sends matched bursts from two fairness IDs at the same priority and reports served counts and p95 client-observed duration per tenant. That duration includes backend generation time; it is not a pure queue-wait measurement.

## Gateway tenant policy

For gateway-mediated traffic, configure authenticated tenants with objectives that reference a pool in the selected namespace. For example:

```json
{
  "tenants": {
    "interactive-team": { "inferenceObjective": "interactive" },
    "batch-team": { "inferenceObjective": "batch" }
  }
}
```

The rest of each tenant policy (allowed models, classification, rate, concurrency, and token limits) remains required. `maxWaitMs` is part of the request's `gateway_requirements`; it is never read from a raw HTTP header.

## What to record

Keep output from both scripts with the commit/PR evidence. Repeat at least three priority runs and note the completion sequence, per-request elapsed time, and counts of 200, 429, 504, and client timeouts. For equal-priority fairness, compare each tenant's served count and p95 client-observed duration under the same burst. Do not claim fairness or priority behavior from unit tests alone; the cluster experiment must pass first.
