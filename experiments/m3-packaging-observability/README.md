# M3 packaging and observability validation

## Goal

Verify that the Helm chart installs the operator and CRD in kind, reconciles a sample `InferenceService` to `Ready`, exports its phase metric, and removes chart-owned runtime resources on uninstall while retaining the CRD.

## Environment

See [raw/environment.txt](raw/environment.txt) and the captured [E2E output](raw/e2e.txt).

## Command

```bash
CLUSTER_NAME=m3-evidence-20261201 ./hack/e2e-m3.sh
```

The script builds the fake backend, operator, and preloader images; creates an isolated kind cluster; installs the chart; applies `config/samples/inferenceservice_fake.yaml`; waits for `Ready`; reads the metrics endpoint through a port-forward; deletes the sample; uninstalls the Helm release; and deletes the cluster it created.

## Result

**Passed.** The sample reached the Ready condition. The metrics endpoint returned:

```text
llm_platform_inferenceservice_phase{name="demo-fake",namespace="default",phase="Ready"} 1
```

After uninstall, the release Deployment, metrics Service, and ClusterRole were absent. The `inferenceservices.inference.llmplatform.dev` CRD remained, as Helm intentionally does not remove CRDs on uninstall.

This validates the chart's local fake-backend path. It does not measure production serving performance, a real model, Prometheus ingestion, or cloud infrastructure.

## Claim

C-301 in `CLAIMS.md` records this functional smoke-test result. It is not a performance claim.
