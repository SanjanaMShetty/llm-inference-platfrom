# M6 DRA validation record

This experiment validates claim construction and scheduler integration with the Kubernetes DRA example driver. It is separate from real-GPU performance evidence.

## Run matrix

| Scenario | Setup | Expected result | Observed |
| --- | --- | --- | --- |
| Matching per-service claim | Example gpu.example.com DeviceClass; attainable memory floor | One template-created claim per pod; pod Ready; allocated device appears in status | Pending |
| Impossible memory floor | Floor exceeds every advertised mock device | Pod Pending; phase Unschedulable; scheduler reason visible in status | Pending |
| Shared claim | Two services reference one pre-created compatible claim | Both pods Ready; status identifies the shared device | Pending |
| Restricted shared claim | Restricted service references a shared claim | API server rejects the object | Pending |
| One-device rollout | Update an accelerator-backed service with one matching device | Old pod releases device, then replacement becomes Ready; downtime measured | Pending |

Use Kubernetes 1.34+ with DRA enabled. Install the mock driver and DeviceClass by following the official tutorial at https://kubernetes.io/docs/tutorials/cluster-management/install-use-dra/. See ../../docs/M6.md for the service fields and status contract.

## Evidence to capture

- Kubernetes version, driver version, DeviceClass and advertised capacity.
- Claim and pod YAML for each scenario.
- allocatedDevices status for successful allocations.
- Scheduler event/reason and elapsed time for the impossible selector.
- Rollout start, old-pod termination, replacement Ready time, and downtime.
- On NVIDIA hardware only: scheduling latency, single-service vs shared throughput, and memory-fraction/OOM results.

The example driver provides scheduling evidence only. It does not establish GPU throughput, inference latency, or memory isolation.


## Local no-GPU acceptance validation

Validated on 2026-12-05 against kind cluster **llm-m6-dra** with Kubernetes v1.35.0, the upstream **dra-example-driver**, and the project operator. These checks exercise scheduler and API behavior; they do not measure NVIDIA GPU performance.

| Scenario | Result |
| --- | --- |
| Matching device claim | Service reached **Ready**; **AcceleratorApplied=True/DevicesAllocated** reported the allocated mock device. |
| Impossible memory floor (999Gi) | Service reached **Unschedulable**; Ready status included the scheduler's placement reason. |
| Shared claim | Two Internal services became Ready and their pods referenced the same pre-created **shared-gpu** claim. |
| Restricted shared claim | Server-side dry-run was rejected by the admission rule that forbids shared device claims for Restricted services. |
| One-device rollout | With **NUM_DEVICES=1**, the Deployment used **Recreate** and completed a model-triggered rollout without deadlock. The driver was restored to nine devices afterward. |
| Local code checks | **make check** completed successfully, including vet and race-enabled Go tests. |

The kind checks use the example driver and fake backend. The NVIDIA DRA driver path, GPU throughput/memory sharing, and real hardware rollout downtime remain hardware-specific validations.
