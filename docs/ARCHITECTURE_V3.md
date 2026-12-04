# Architecture of Mountpoint for Amazon S3 CSI Driver v3

This page describes the v3 architecture. For the v2 architecture, where each volume gets its own Mountpoint Pod, see [ARCHITECTURE.md](./ARCHITECTURE.md).

The CSI Driver uses [Mountpoint for Amazon S3](https://github.com/awslabs/mountpoint-s3) to present an S3 bucket as a volume in your pods. In v3, every Mountpoint process on a node runs inside one long-lived pod on that node, the mounter, instead of in a Mountpoint Pod per volume. Because the mounter runs before any workload, its memory and CPU are already reserved on the node when the scheduler and the autoscaler place workloads.

The driver has three components:

| Component | Kubernetes object | Binary | Role in v3 |
|---|---|---|---|
| Node | DaemonSet `s3-csi-node` | `aws-s3-csi-driver` | Implements the CSI Node Service. Mounts and unmounts volumes, writes credentials, and tracks every mount on the node. |
| Mounter | DaemonSet `s3-csi-mounter` | `aws-s3-csi-daemonset-mounter` | Receives mount requests from the node component and runs one Mountpoint process per volume. |
| Controller | Deployment `s3-csi-controller` | `aws-s3-csi-controller` | Runs in drain-only mode: it only cleans up Mountpoint Pods left by v2. |

The node and mounter components run as a pair on every node. To give different nodes different mounter settings, `additionalDaemonSets` adds more pairs, `s3-csi-node-<name>` and `s3-csi-mounter-<name>`, each on its own set of nodes. See [Mixed node fleets](#mixed-node-fleets).

```mermaid
flowchart LR
  kubelet["kubelet"] -- "CSI gRPC<br/>csi.sock" --> node["s3-csi-node<br/>(CSI Node Service)"]
  node -- "mount request + FUSE fd<br/>/comm/mount.sock" --> mounter["s3-csi-mounter"]
  node -- "credentials<br/>/comm/&lt;pv&gt;/" --> comm[("comm volume<br/>tmpfs, 10Mi")]
  mounter --- comm
  mounter -- "spawns, one per volume,<br/>each as its own UID" --> mp1["mount-s3 (PV a)"]
  mounter --> mp2["mount-s3 (PV b)"]
  mp1 -. "reads its own credentials" .-> comm
```

## The Node Component (`s3-csi-node`)

The node component runs on every node through a DaemonSet. It implements the [CSI Node Service RPCs](https://github.com/container-storage-interface/spec/blob/master/spec.md#node-service-rpc) and registers with kubelet through the `node-driver-registrar` sidecar.

* `NodePublishVolume`: kubelet calls this when a pod on the node uses an S3 volume, and again periodically while the pod runs (the driver sets `requiresRepublish`). The first call for a volume on a node creates one FUSE mount, the *source*, at `plugins/s3.csi.aws.com/v3_mnt/<pv>`, and asks the mounter to start a Mountpoint process for it. Every pod using that volume on the node gets a bind mount of the source at its *target* path. Later calls refresh the volume's credentials.
* `NodeUnpublishVolume`: kubelet calls this when the pod no longer needs the volume. The node component removes the pod's bind mount. When the last pod using the volume is gone, it also unmounts the source, which makes the Mountpoint process exit, and removes the volume's credentials and records.
* `NodeGetInfo`: kubelet calls this when it registers the driver. The node component reports how many S3 volumes the node can mount, which the scheduler then respects. See [Volume limits](#volume-limits).

### Startup

When `s3-csi-node` starts, it:

1. Takes an exclusive lock on `plugins/s3.csi.aws.com/node.lock`. If another `s3-csi-node` already works on the node, for example because two DaemonSets match it, this one waits here and never touches the node's mounts.
2. Rebuilds its in-memory *mount map* from the meta files in `plugins/s3.csi.aws.com/meta/` and the kernel's mount table. A volume whose source is still mounted is recovered with its UID and its pods' bind mounts. A volume whose source is gone is cleaned up.
3. Discovers the mounter pod on its node, by the label `app=s3-csi-mounter`. It reads the mounter's comm directory, image and volume limit from that pod. If no mounter is running yet, `s3-csi-node` still starts and serves the volumes already on the node, and fails new mounts until a mounter appears.
4. Starts two background loops:
   - **Comm directory watch:** checks every few seconds that the mounter is still there, and rediscovers it if it's replaced.
   - **Periodic cleanup:** every 2 minutes, tears down volumes whose source or last consumer is gone.
5. Removes the node's `s3.csi.aws.com/agent-not-ready` startup taint once its gRPC server is listening and it has found a mounter for the first time. So with the taint set on new nodes, workloads only land on a node after its mounter is running.

### Mounting a volume

The mount map has one entry per volume (PV) on the node, keyed by the PV name, and serialises concurrent calls for the same volume. When a second pod on the node uses the same volume, it shares the existing Mountpoint process if it's compatible with it. Compatible means the same mount options, authentication source and `fsGroup`, and for pod-level credentials the same namespace, service account and IAM role. Otherwise its `NodePublishVolume` fails until every pod using the volume on that node is gone. The rules are in `ValidateCompatibility` in `pkg/driver/node/mounter/mount_map.go`.

This is what happens when kubelet calls `NodePublishVolume`:

```mermaid
sequenceDiagram
    participant kubelet as kubelet
    participant csiNode as s3-csi-node<br/>CSI Node Service
    participant mounter as s3-csi-mounter
    participant kernel as Linux Kernel

    kubelet->>csiNode: NodePublishVolume (PV, target path)
    alt Target is mounted but its Mountpoint is dead
        csiNode-->>kubelet: Aborted the first time, then success with a warning in the log (the workload pod must be recreated)
    end
    Note over csiNode: Lock the volume's mount map entry
    alt Source is mounted and healthy
        csiNode->>csiNode: Check the new pod is compatible with the running mount
    else Source is not mounted (first pod, or its Mountpoint died)
        csiNode->>csiNode: Clean up anything a previous attempt left
        csiNode->>csiNode: Allocate a UID for the volume's Mountpoint
        csiNode->>csiNode: Write meta/<pv>.meta.json (PV, UID, mount parameters)
    end
    csiNode->>csiNode: Re-secure /comm and mount.sock as root-owned
    csiNode->>csiNode: Write credentials to /comm/<pv>/, owned by the UID, mode 0700
    alt Target already mounted (periodic republish)
        csiNode-->>kubelet: Success (credentials refreshed)
    else Source already mounted (another pod shares it)
        csiNode->>kernel: Bind mount source to target
        csiNode-->>kubelet: Success
    else New mount
        csiNode->>kernel: Open /dev/fuse and mount it at the source path
        csiNode->>mounter: Send bucket, args, env, PV name, UID and the FUSE fd over /comm/mount.sock
        mounter->>mounter: Start mount-s3 as the UID
        loop Until mounted, or /comm/<pv>.error appears, or 2 minutes pass
            csiNode->>kernel: Is the source mounted?
        end
        csiNode->>kernel: Bind mount source to target
        csiNode-->>kubelet: Success
    end
```

A target whose Mountpoint died, for example because the mounter restarted, stays broken: the driver doesn't remount it, because a new mount wouldn't reach the pod's running containers. The first republish returns `Aborted`, so kubelet records one `FailedMount` event telling you to recreate the pod. Later republishes succeed and log the same warning, because kubelet shares a volume's retry backoff between every pod on the node that uses it, and repeated failures would slow down the healthy pods.

If the FUSE mount, the mount request or the bind mount fails, the node component cleans up what it created. When that cleanup succeeds, it also deletes the meta file, frees the UID and drops the mount map entry, so the next retry starts fresh. When the cleanup fails, it keeps all three, so the next retry or the periodic cleanup finishes the job.

### Credentials

The node component writes each volume's credentials into a directory only that volume's Mountpoint process can read: `/comm/<pv>/`, owned by its UID with mode 0700. The files have fixed names, such as `token` for IRSA, `eks-pod-identity-token` for EKS Pod Identity, and `s3-csi-config` and `s3-csi-credentials` for long-term keys. The Mountpoint process's environment points at them through the path `/comm/<pv>` inside the mounter.

Service account tokens expire, so kubelet calls `NodePublishVolume` again periodically, and the node component rewrites the token each time. For pod-level credentials, the IAM role is recorded when the volume is first mounted on the node, and refreshes keep using it. A new pod whose service account has a different role can't share the mount until it's gone.

### Unmounting a volume

`NodeUnpublishVolume` unmounts the pod's target and lowers the volume's reference count. When the last pod using the volume is gone, the node component:

1. Removes the credentials directory `/comm/<pv>/`. If `/comm/<pv>.error` exists, the Mountpoint died after its mount succeeded, so the node component logs its content as an error before removing it.
2. Unmounts the source. The kernel then tears down the FUSE connection and the Mountpoint process exits.
3. Deletes `meta/<pv>.meta.json`, then frees the UID, then drops the mount map entry.

The periodic cleanup does the same for volumes whose source died or whose pods went away without `NodeUnpublishVolume` reaching the node component, for example while it was restarting.

## The Mounter Component (`s3-csi-mounter`)

The mounter runs on every node through a DaemonSet with the `OnDelete` update strategy, because replacing it would end every mount on its node. It listens on `/comm/mount.sock` and starts one Mountpoint process for each mount request. Its pods are labelled `s3.csi.aws.com/max-volumes-per-node` with the pair's `maxVolumesPerNode`, which the node component reads.

The mounter runs as root, so the kernel clears each Mountpoint process's capabilities when it switches to that process's UID. It drops every other capability, and keeps only:
- `SETUID` and `SETGID`, to run each Mountpoint as its own UID and GID with no supplementary groups;
- `KILL`, to signal its child processes on shutdown;
- with a cache, `CHOWN`, `DAC_OVERRIDE` and `FOWNER`, to create and remove each volume's cache directory.

Its root filesystem is read-only, and privilege escalation is disabled.

```mermaid
sequenceDiagram
    participant csiNode as s3-csi-node
    participant mounter as s3-csi-mounter
    participant mp as mount-s3 process

    Note over mounter: On start: empty the cache volume, listen on /comm/mount.sock
    loop One connection at a time
        csiNode->>mounter: Mount options and FUSE fd
        mounter->>mounter: Check the UID is in range and not in use, the PV has no running Mountpoint, and a volume slot is free
        mounter->>mounter: Set --memory-target and --max-cache-size from the limit strategies
        opt PV asks for a cache
            mounter->>mounter: Create /cache/uid-<N>/, owned by the UID
        end
        mounter->>mp: Start mount-s3 as the UID, with the FUSE fd
        alt Launch refused or failed
            mounter->>mounter: Write /comm/<pv>.error
        end
    end
    mp-->>mounter: Exits (on unmount, or on failure)
    mounter->>mounter: Remove /cache/uid-<N>/, then free the UID and the volume slot
    opt Exit code is not 0, or killed by a signal
        mounter->>mounter: Write the exit code or signal and the tail of stderr to /comm/<pv>.error
    end
    Note over mounter: On shutdown: SIGTERM every Mountpoint, wait, then empty the cache volume
```

### Mount errors

The mount socket only carries requests to the mounter, so the mounter reports failures back through `/comm/<pv>.error`. It writes the file atomically, as a temporary file renamed into place, when it refuses a request or when a Mountpoint process fails. For a failed process, the file says how it ended, for example `Mountpoint exited with code 1` or `Mountpoint was killed by signal SIGKILL`, followed by the last 4 KiB of its stderr (`--stderr-capacity`). On SIGKILL, it adds a hint about running out of memory.

While a mount waits for Mountpoint to serve, the node component polls for this file. When it appears, the node component removes it and fails `NodePublishVolume` with its content and a `kubectl logs` command for the mounter. The mounter logs each Mountpoint's full stdout and stderr, and its own messages about the mount, with each line prefixed by `[<pv>]`, so the command filters with `grep -F '[<pv>]'`.

### Memory and cache limits

All the Mountpoint processes on a node share the mounter container's resources, so the mounter splits them between volumes:

* **Memory (`memoryLimitStrategy: equalSplit`, the default):** the mounter keeps 64 MiB of `resources.requests.memory` for itself, and also subtracts the cache's tmpfs if the cache is in memory. It divides the rest by `maxVolumesPerNode` and passes each share as Mountpoint's `--memory-target`. Each share must be at least 512 MiB. With `none`, `--memory-target` is left to each PV's `mountOptions`. See [MEMORY.md](./MEMORY.md).
* **Cache (`cache.limitStrategy: equalSplit`):** the mounter divides 95% of the cache volume by `maxVolumesPerNode`, and passes each share as `--max-cache-size`. With `none`, it's left to each PV's `mountOptions`. The cache volume is an `emptyDir` on disk or in memory, or an `ephemeral` volume. Each volume gets its own directory, `/cache/uid-<N>/`. See [CACHING.md](./CACHING.md).

The Helm chart checks these numbers when it renders, so a configuration whose shares are too small fails at install time.

### Volume limits

`maxVolumesPerNode` (default 4) caps how many S3 volumes a node can mount. It's enforced in two places:

* **The scheduler:** the node component reports the limit in `NodeGetInfo`, read from its mounter's `s3.csi.aws.com/max-volumes-per-node` label. Kubelet records it in the node's `CSINode` object, and the scheduler doesn't place a pod on a node that would go over it. While no mounter runs on a node, the node component reports its pair's configured limit. When the mounter's limit changes, kubelet picks it up within about 10 seconds on EKS 1.34 and later and Kubernetes 1.35 and later. On earlier versions, kubelet only reads it when `s3-csi-node` starts.
* **The mounter:** it refuses to start more Mountpoint processes than `maxVolumesPerNode`. A volume slot stays taken while its cache directory is still being removed.

`maxVolumesPerNode: 0` means no limit. It's only allowed when both limit strategies are `none`, because `equalSplit` divides by it.

## The Controller Component (`s3-csi-controller`)

In v3, the controller never creates Mountpoint Pods. It runs a periodic cleaner for the Mountpoint Pods v2 left behind on upgrade:

* It removes workloads that no longer exist from each `MountpointS3PodAttachment` (S3PA). When a Mountpoint Pod has no workloads left, it annotates it with `needs-unmount` so the node component unmounts it.
* It deletes S3PAs with no Mountpoint Pods left.
* It deletes completed Mountpoint Pods and leftover Headroom Pods.

## Files on a node

Paths are under `/var/lib/kubelet`.

```
pods/<workload-pod-uid>/volumes/kubernetes.io~csi/<pv>/mount   target: bind mount of the source
pods/<mounter-pod-uid>/volumes/kubernetes.io~empty-dir/
├── comm/               tmpfs, 10Mi; /comm in the mounter. root, 0711
│   ├── mount.sock      mount requests from s3-csi-node. root, 0600
│   ├── <pv>/           a volume's credentials. Its Mountpoint's UID, 0700
│   └── <pv>.error      written by the mounter when it refuses a mount or a Mountpoint fails
└── cache/              only with a cache; /cache in the mounter
    └── uid-<N>/        one per Mountpoint process
plugins/s3.csi.aws.com/
├── node.lock           one s3-csi-node at a time
├── meta/<pv>.meta.json the volume's PV name, volume handle, UID, comm directory and mount parameters
├── v3_mnt/<pv>         source: the volume's FUSE mount
└── mnt/<mp-pod-name>   only v2 mounts still running after an upgrade
```

## Isolation between volumes

Each Mountpoint process runs as its own UID, from 65536 to 131071, with a matching GID and no supplementary groups. So the kernel keeps volumes apart:

* A Mountpoint can only read its own credentials directory.
* It can't create, delete or list anything in `/comm`, which root owns with mode 0711.
* It can't use the mount socket, which root owns with mode 0600. The node component re-secures both on every publish, because a restarted mounter brings a new comm volume.
* Its cache directory is only accessible to its own UID.
* The mounter refuses a UID or a PV that still has a Mountpoint process, so two volumes never share a UID, and one volume never has two Mountpoints.

## Upgrades and version skew

Because the mounter is `OnDelete`, a `helm upgrade` or an EKS add-on update replaces `s3-csi-node` on every node but leaves each mounter on its old version until its pod is deleted. Mounts keep working throughout. When `s3-csi-node` finds a mounter running a different image, it logs a warning with both images and the steps to update the mounter: cordon and drain the node, delete its mounter pod, then uncordon it. Recycling the node does the same.

During a v1 or v2 to v3 upgrade, existing mounts keep running. The node component recognises a target that v1 (systemd) or v2 (a Mountpoint Pod, under `plugins/s3.csi.aws.com/mnt/`) mounted, and keeps refreshing its credentials through the old paths. With `supportLegacyPodMounts`, it also watches v2 Mountpoint Pods and unmounts them when the controller marks them `needs-unmount`. New mounts always use v3. See [UPGRADING_TO_V3.md](./UPGRADING_TO_V3.md).

## Mixed node fleets

Each entry in `additionalDaemonSets` adds another pair of node and mounter DaemonSets, `s3-csi-node-<name>` and `s3-csi-mounter-<name>`, so different nodes can have different mounter settings, such as a bigger `maxVolumesPerNode` and memory request on large nodes. Every node runs exactly one pair: one `s3-csi-node` and one mounter. If two pairs match a node, the node lock keeps one `s3-csi-node` working and the other waiting, and new mounts on that node can fail until the overlap is fixed (see [TROUBLESHOOTING.md](./TROUBLESHOOTING.md#my-node-runs-more-than-one-s3-csi-node-pod)).

To configure it, see [MIXED_FLEET_CONFIG.md](./MIXED_FLEET_CONFIG.md).

## Key code

| Area | Code |
|---|---|
| Node startup | `pkg/driver/driver.go` (`NewDriver`) |
| Mount, unmount, cleanup, recovery | `pkg/driver/node/mounter/daemonset_mounter.go` |
| Mount map and sharing rules | `pkg/driver/node/mounter/mount_map.go` |
| Meta files | `pkg/driver/node/mounter/mount_map_persistence.go` |
| UID allocation | `pkg/driver/node/mounter/uid_allocator.go` |
| Comm directory and socket permissions | `pkg/driver/node/mounter/path_ownership.go` |
| Volume limit reported to kubelet | `pkg/driver/node/mounter/volume_limit.go` |
| Node lock | `pkg/driver/nodelock/nodelock.go` |
| Startup taint | `pkg/driver/node/taint.go` |
| Mount request protocol | `pkg/mountpoint/mountoptions/mount_options.go` |
| Mounter: accept loop and startup | `cmd/aws-s3-csi-daemonset-mounter/main.go`, `handler.go` |
| Mounter: launching and tracking Mountpoint | `cmd/aws-s3-csi-daemonset-mounter/process_manager.go` |
| Mounter: memory and cache limits | `cmd/aws-s3-csi-daemonset-mounter/memory_target.go`, `cache_limits.go` |
| Controller (drain-only) | `cmd/aws-s3-csi-controller/csicontroller/drain_stale_attachment_cleaner.go` |
| Helm: DaemonSet pairs and validations | `charts/aws-mountpoint-s3-csi-driver/templates/node.yaml`, `mounter-daemonset.yaml`, `_helpers.tpl` |
