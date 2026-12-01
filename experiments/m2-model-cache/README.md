# M2: model weight cache

## Questions

1. How much faster is a warm start than a cold start, and how much does the shared cache
   save when scaling from one replica to N, compared with every replica downloading?
2. How many bytes does each replica fetch?
3. How fast is the cache populated, and how does that depend on the storage class?
4. Is a damaged cache detected and repaired, and what does each verification mode cost?

## Setup

- Commit: `<git sha>` (see `environment.txt`)
- Cluster: kind, 1 control-plane + 1 worker, default `standard` storage class
- Source: synthetic, throttled to `RATE` per pod for cold/warm runs; unthrottled for throughput
- Sizes: `SIZES`, replicas: `REPLICAS`, runs: `RUNS` (record them)

## Commands

```bash
hack/capture-env.sh > experiments/m2-model-cache/environment.txt
mkdir -p experiments/m2-model-cache/raw

make test-cache                                  | tee experiments/m2-model-cache/raw/unit-tests.txt
make cover                                       | tee experiments/m2-model-cache/raw/coverage.txt
make test-run RUN=TestModelCacheAdmission        | tee experiments/m2-model-cache/raw/admission.txt
make test-run RUN=TestSteadyStateWithACache      | tee experiments/m2-model-cache/raw/steady-state.txt

make cluster load-image preloader-load install-crds   # operator running in another terminal
make e2e-m2                                      | tee experiments/m2-model-cache/raw/e2e.txt
make measure-cache MODE=coldwarm RUNS=5          | tee experiments/m2-model-cache/raw/coldwarm.csv
make measure-cache MODE=throughput RUNS=5        | tee experiments/m2-model-cache/raw/throughput.csv
# optional: another storage class
STORAGE_CLASS=<class> make measure-cache MODE=throughput RUNS=5 | tee experiments/m2-model-cache/raw/throughput-<class>.csv
```

## Results

Collected 2026-12-01 with Go 1.26.0, kind v0.33.0 (one control-plane and one worker),
Kubernetes v1.37.0, and the default standard local-path storage class. The synthetic
cold/warm source was throttled to 64 MiB/s per pod; sizes were 512 MiB and 2 GiB, with
three replicas and five runs per size/mode. Throughput used the default 1 GiB size and
five runs. See environment.txt and raw/.

Validation passed: make test-cache, make test (race detector and envtest), make cover
(79.4% total statement coverage), admission and steady-state focused tests, make e2e-m2,
formatting, vet, golangci-lint v2.12.0, Go build, and all three CI Docker image builds.
Repeated generation produced identical deepcopy, CRD, and RBAC hashes.

Cold and warm, per size (median [min–max] over five runs):

| Size | Mode | cold_ready_s | cold_preload_ms | scale_to_3_s | added pod preload_ms (mean) | bytes fetched by added pods |
|------|------|--------------|-----------------|--------------|-----------------------------|-----------------------------|
| 512 MiB | persistent | 15.52 [15.37–20.75] | 8,729 [8,691–9,013] | 6.53 [6.45–6.68] | 0 | 0 |
| 512 MiB | ephemeral | 16.04 [11.06–16.95] | 8,884 [8,749–9,186] | 16.55 [11.51–16.63] | 8,937 [8,716–9,451] | 1,073,741,824 (1 GiB) |
| 2 GiB | persistent | 45.47 [45.37–46.58] | 35,468 [34,906–36,306] | 6.53 [6.46–6.62] | 0 | 0 |
| 2 GiB | ephemeral | 41.08 [41.02–41.10] | 35,675 [34,395–36,269] | 41.68 [41.60–46.79] | 35,491 [34,430–39,510] | 4,294,967,296 (4 GiB) |

Median scale-out time was 2.53x faster with the shared cache at 512 MiB
(16.55 s / 6.53 s) and 6.38x at 2 GiB (41.68 s / 6.53 s). The initial cold-ready
wall-clock times do not show the same speedup; they include scheduling, probes, and
storage provisioning. Use the preloader timings and scale-out byte counts when describing
the cache behavior.

Population throughput (1 GiB, five runs):

| Storage | populate_MiB_per_s (median, range) | manifest_ms (median, range) |
|---------|------------------------------------|-----------------------------|
| persistent (standard) | 334.2 [233.3–442.7] | 1,373 [1,221–1,780] |
| ephemeral | 348.8 [241.3–452.1] | 1,347 [1,294–1,584] |

Verification cost from warm-start preloader logs for a 256 MiB model:

| Mode | Size | bytesVerified | durationMs |
|------|------|---------------|------------|
| Size | 256 MiB | 0 | 0 (one observation) |
| Checksum | 256 MiB | 268,435,456 | 282 (210–354, two observations) |

Correctness from the final make e2e-m2 run:

| Check | Result |
|-------|--------|
| 3 replicas, one download, bytes fetched in total | Pass: 268,435,456 bytes |
| 3 replicas racing on an empty cache: downloaders | Pass: exactly 1 |
| Truncated file repaired (Size mode): bytes re-fetched | Pass: 67,108,864 bytes (one of four files) |
| Flipped byte: caught by Size mode / by Checksum mode | Pass: no / yes |
| Ephemeral replicas each fetch the full size | Pass: both fetched 268,435,456 bytes; no PVC |
| Removing modelCache removes init container, volume, claim | Pass |

Raw evidence files: raw/coldwarm.csv, raw/throughput.csv, raw/verification.txt,
raw/e2e.txt, raw/unit-tests.txt, raw/full-tests.txt, raw/coverage.txt,
raw/admission.txt, and raw/steady-state.txt.

## What this does not show

- Wall-clock columns carry several seconds of noise from 5 s probe periods and one-second
  Kubernetes timestamps; the preloader's own millisecond figures are the precise ones.
- Each pod's throttle is independent. A real origin shares bandwidth between replicas, which
  would make the ephemeral baseline worse than measured here.
- kind's `standard` class is node-local disk. It says nothing about NFS, CephFS or a
  vendor CSI driver; repeat the throughput run with `STORAGE_CLASS` on those to compare.
- The page cache makes repeated reads of the same file faster; Checksum warm starts on
  a recently written model understate the cost of a truly cold read.
- The fake backend does not read the weights. Cache correctness and cost are measured; the
  model server's load time from the cache needs real vLLM (the cloud evidence milestone).
- No real model, no GPU, no real origin.

## Raw data

- `raw/*`
