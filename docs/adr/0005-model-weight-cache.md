# ADR 0005: A shared, verified weight cache filled by an init container

- Status: accepted
- Date: 2026-11-29

## Context

A model server cannot serve until its weights are on local storage, and the weights are far
larger than the server. Without a cache, every new replica downloads them again, so
scale-out time and origin load both grow with model size and replica count. The platform
needs the cost to be paid once, to be able to recover from a damaged cache, and to be
measurable.

## Decision

- **A PersistentVolumeClaim per InferenceService**, owned by it, mounted by every replica.
  `Ephemeral` swaps it for a per-pod `emptyDir` and exists as the measurement baseline.
- **A preloader init container** fills the cache before the server starts and exits 0 only
  when the cache is complete and verified. The server mounts the cache read-only.
- **A ready marker written last** (atomically) records the source fingerprint and every
  file's size and checksum. It is removed first when a repair begins, so a crash can never
  leave a cache that looks complete.
- **Warm start from the marker alone**, with no manifest fetch and no network, so replicas
  start while the origin is down.
- **Two verification modes**: `Size` (default; stat only) and `Checksum` (re-hash on every
  start). The trade-off is stated in `docs/model-cache-storage.md`.
- **A file lock with a heartbeat** keeps replicas from all downloading at once. A waiter that
  sees the marker appear stops waiting. A stale lock (content unchanged for the stale
  timeout, judged on the waiter's own clock) is taken over by renaming it away. The lock is
  an efficiency measure: downloads are written to unique temporary files, verified, and
  renamed, so duplicate downloaders could waste bandwidth but not corrupt the cache.
- **A bad cache is repaired file by file**: existing files are re-hashed, good ones are kept,
  and only damaged or missing files are fetched again.
- **Status** carries a `ModelCacheReady` condition (`Empty`, `Populating`, `Ready`, `Failed`,
  `Provisioned`) derived from the claim and from the newest pod's preloader, so it follows
  the most recent verification rather than the first success.
- **The claim is deleted when the spec drops `modelCache`**, but only if this operator owns
  it. It is a cache and can always be fetched again; Kubernetes keeps the claim until no pod
  uses it. `storageClassName` and `accessMode` are immutable (CEL transition rules) because
  the claim's are.
- **The Deployment's progress deadline is raised** to preload timeout + weight-load time +
  five minutes, so a long download is not reported as a failed rollout.

## Alternatives considered

- **A Job that fills the cache, with replicas gated on it**: avoids concurrency but adds a
  second workload to orchestrate and fails on a multi-node ReadWriteOnce setup; the init
  container is self-healing, because every start re-verifies.
- **`flock`**: unreliable on some network file systems.
- **Leader election through Kubernetes Leases in the preloader**: needs RBAC and a client
  library in a tiny image, for a lock that is only an optimization.
- **A node-level cache DaemonSet or peer-to-peer distribution**: the right answer for very
  large fleets, and far more machinery than this project needs.
- **One cache shared by all services of the same model**: saves more, but needs ownership
  and garbage-collection rules across InferenceServices. Listed as future work.

## Consequences

- The first replica pays the download; later replicas, and replicas after a restart, do not.
  On `ReadWriteOnce` storage, replicas must share a node. Multi-node clusters need a
  `ReadWriteMany` class.
- `Size` mode cannot see flipped bytes. That is deliberate and tested; use `Checksum` when
  integrity matters more than start time.
- New weights published under an unchanged manifest URL are not noticed by warm starts.
- Changing the model leaves the previous model's directory on the volume until the claim is
  recreated.
- The synthetic source hashes its generated data once to build a manifest; that time is
  reported separately in the preloader log.
