# Where to keep model weights

Model weights are large (gigabytes to hundreds of gigabytes), and a replica cannot
serve until it has them. How the weights reach each replica decides how long a
scale-out takes and how much load lands on the origin. This page compares the
options and says why the platform is built the way it is.

## The options

| Option | How it works | Good at | Costs |
|---|---|---|---|
| **Fetch at start, per pod** (`persistence: Ephemeral`) | Each pod downloads into an `emptyDir` | Nothing to provision; works anywhere | Every replica pays the full download, the origin serves N copies, scale-out time grows with model size, and the origin is on the critical path of every start |
| **Node-local volume, ReadWriteOnce** (kind's `standard` class, local PVs) | One claim; pods on the same node share it | Fast local disk, no network file system; the first pod downloads and the rest start warm | Scoped to one node: replicas on other nodes cannot mount it, and the data dies with the node. A single-node setup such as kind shares it perfectly |
| **Shared network file system, ReadWriteMany** (NFS, CephFS, cloud file services, vendor CSI drivers such as Dell's PowerScale CSI; check each driver's documentation for supported access modes) | One claim mounted on every node | One download per cluster and warm starts on any node | Every replica reads the model over the network at load time, so the file system's read throughput becomes your scale-out ceiling; consistency and locking behaviour depend on the protocol and mount options |
| **Object store fetch at start** (S3, GCS, presigned URLs) | Each pod streams the weights from object storage | Durable, versioned origin; parallel range requests | Same per-replica download as the first row. It works well as the *origin* behind a shared cache, not as a replacement for one |
| **Bake weights into the image** | The registry and node image cache do the sharing | No runtime fetch logic | Huge images, slow pulls, a rebuild and a push for every model change, and the registry becomes the bottleneck |
| **Node cache service or peer-to-peer distribution** | A DaemonSet or a peer network serves blocks | Scales to very large fleets | Real operational complexity. Out of scope here |

## What this platform does

- **A claim per service, shared by its replicas, filled once.** An init container (the
  preloader) fills and verifies the cache before the model server starts. The first pod
  downloads; every later pod finds a ready marker and starts without touching the origin.
- **`ReadWriteOnce` by default, `ReadWriteMany` when you need it.** The default makes the
  platform work on a laptop with kind. On a multi-node cluster, set `accessMode:
  ReadWriteMany` and a storage class that supports it, or replicas scheduled onto other
  nodes cannot start.
- **`Ephemeral` as the baseline.** It is the "no shared cache" case, so the benefit of the
  cache can be measured rather than asserted. It is also the fallback on clusters without
  volume support.
- **The origin is pluggable.** An HTTP manifest (which can point at an object store through
  presigned URLs) is the real source. A synthetic source generates deterministic data with a
  configurable rate so the cache can be tested and measured without a network.

## Why a warm start does not need the origin

The ready marker records a fingerprint of the source configuration (the manifest URL, or the
synthetic parameters) and the size and checksum of every file. A warm start compares the
fingerprint and checks the files against the marker. It never fetches the manifest, so a
replica can start while the origin is down. The price is that publishing new weights under
the same URL is not noticed: version your URLs, or use `verify: Checksum` to catch content
drift on the volume itself.

## Checking the cache on every start

| `verify` | What it reads | Catches | Misses |
|---|---|---|---|
| `Size` (default) | file metadata only | missing files, truncation | flipped or rotted bytes that keep the size |
| `Checksum` | every byte of every file | any corruption | nothing, but costs a full read of the model on every pod start |

Re-hashing a large model on each start is a real cost: the Checksum warm start is
proportional to model size divided by read throughput. Measure it (`bytesVerified` and
`durationMs` in the preloader log) before choosing it for large models.

## Notes for network file systems

The design avoids assumptions that break on NFS-style storage:

- **No `flock`.** The preloader writes a candidate file before publishing it with a hard
  link. The cache volume must support hard links. A link fails if another replica has
  already published a lock, and waiters can recover a partial lock left by an older build.
- **No clock comparison between nodes.** A waiter does not read a lock's modification time.
  The holder rewrites the lock's content every quarter of the stale timeout, and a waiter
  calls it stale only when the content has not changed for the whole timeout, measured on
  the waiter's own clock.
- **Atomic publication.** Downloads go to a unique temporary file, are checked against the
  manifest's size and checksum, synced, and renamed into place. The ready marker is written
  last, the same way, and removed first when a repair starts. A reader never sees a partial
  file or a marker that lies.
- **Visibility lag.** Close-to-open consistency and attribute caching mean a replica may not
  see another replica's new marker immediately. Waiters poll, so this costs a poll interval,
  not correctness.
- **The lock is an optimization, not a safety net.** If a stale-lock takeover race ever
  produced two downloaders, they would write distinct temporary files and rename identical,
  verified content. The cost would be a duplicate download, never a corrupt cache.
- **Ownership.** The pod sets `fsGroup` with `OnRootMismatch`, so a large existing volume is
  not recursively re-owned at every start. Some network file systems ignore `fsGroup`; if
  yours does, make the export writable by the preloader's user (65532).

## What the numbers are for

`hack/measure-cache.sh` compares a shared cache against the ephemeral baseline: cold start,
warm start, time to scale from one replica to N, bytes fetched per replica, and how fast the
volume is populated on a given storage class. See `docs/M2.md` for how to run it and what
each measurement does and does not show.
