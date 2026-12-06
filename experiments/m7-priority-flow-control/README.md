# M7 priority and fairness evidence

These experiments use llm-d-router v1.1.0 with the fake backend in kind. They test scheduling behavior without a GPU; they are not model-throughput evidence. Follow the API setup and deployment steps in [deploy/m7/README.md](../../deploy/m7/README.md).

## Priority ordering and wait budget

With the router proxy port-forward active:

```bash
set -o pipefail
M7_PROXY_URL=http://127.0.0.1:8081 bash hack/m7-priority.sh | tee experiments/m7-priority-flow-control/raw/priority-run-1.txt
```

Repeat at least three times and change the output filename. Record the completion sequence and per-request HTTP status and elapsed duration. A valid run has one in-flight low-priority request allowed to finish, high-priority traffic served before other queued lower-priority requests, and one or more queued lower-priority requests rejected at their TTL.

## Equal-priority tenant fairness

```bash
set -o pipefail
M7_PROXY_URL=http://127.0.0.1:8081 bash hack/m7-fairness.sh | tee experiments/m7-priority-flow-control/raw/fairness-run-1.txt
```

Repeat at least three times. The script reports per-tenant served counts and p95 client-observed duration. This duration includes model generation time and is not the same as queue wait; use router flow-control queue metrics for queue-wait analysis. Record the environment, completion sequence, request count, and any rejected or timed-out requests.

`C-701` and `C-702` remain planned until the cluster experiments pass and their raw outputs are committed.
