# Unreleased

### Breaking changes

v3 runs every Mountpoint process on a node in one Mountpoint Runner Pod, `s3-csi-mountpoint-runner`, managed by a DaemonSet, instead of in a Mountpoint Pod per volume, as in v2, or in a `systemd` process on the host, as in v1. v3 mounts create no Mountpoint Pod or `MountpointS3PodAttachment`, so `kubectl get s3pa` and the `mount-s3` namespace only show v2 mounts not yet drained. Read [Upgrading Mountpoint for Amazon S3 CSI Driver to v3](./docs/UPGRADING_TO_V3.md) before you upgrade: it lists every breaking change from v1 and v2, the steps to take for each, and how to roll back. In short:

**Resources and scheduling** ([details](./docs/UPGRADING_TO_V3.md#resources-and-scheduling))
* Each node reserves `4Gi` and `500m` for the Mountpoint Runner, which can preempt Pods on full nodes. ([#797](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/797), [#1057](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1057), [#1187](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1187))
* Each node mounts at most `mountpointRunner.maxVolumesPerNode` S3 volumes, 4 by default. ([#851](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/851), [#1078](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1078))
* New nodes need the startup taint `s3.csi.aws.com/agent-not-ready`. ([#1136](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1136))
* The driver no longer runs on EKS Auto Mode's `system` NodePool by default. ([#1008](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1008))

**Volumes and Mountpoint process sharing** ([details](./docs/UPGRADING_TO_V3.md#volumes-and-mountpoint-process-sharing))
* Pods share a Mountpoint process per PersistentVolume only if their settings match; otherwise they wait. ([#862](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/862), [#1083](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1083))
* Each PersistentVolume needs a unique `volumeHandle` on a node. ([#958](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/958), [#1173](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1173))
* PVs no longer set their Mountpoint's resources or service account. With the default `memoryLimitStrategy: equalSplit`, a PV's `memory-target` is ignored too. ([#952](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/952), [#1127](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1127))
* The cache is one volume per node, with none by default. ([#987](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/987), [#988](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/988), [#989](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/989), [#1038](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1038))

**Installation and upgrades** ([details](./docs/UPGRADING_TO_V3.md#installation-and-upgrades))
* Don't upgrade with `helm upgrade --reuse-values`. ([#1139](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1139))
* The Mountpoint Runner uses `OnDelete`, so changes reach a node only when its Pod is replaced. ([#1035](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1035), [#1167](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1167))
* Kustomize isn't available for v3. Install with Helm or the EKS add-on.

**Security and networking** ([details](./docs/UPGRADING_TO_V3.md#security-and-networking))
* The Mountpoint Runner runs as root, and Mountpoint connects to S3 from its Pods. ([#957](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/957), [#968](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/968), [#988](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/988))
* If you set `node.serviceAccount.create: false`, give the `s3-csi-node` service account `list` on Pods in the driver's namespace, or new mounts fail. ([#797](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/797))

**Upgrading from v2** ([details](./docs/UPGRADING_TO_V3.md#if-youre-upgrading-from-v2))
* The headroom feature, the Mountpoint Pod and Headroom Pod Helm values, and the `mount-s3-critical` PriorityClass are removed. ([#1060](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1060), [#1117](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1117), [#1119](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1119), [#1166](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1166))
* Logs and metrics come from the Mountpoint Runner Pods instead of the Mountpoint Pods in `mount-s3`. ([#1137](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1137))
* On OpenShift, files are owned by UID and GID 1000 instead of the namespace's assigned UID. ([#968](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/968))
* New Pods can wait while `s3-csi-node` rolls out. ([#1035](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1035), [#1187](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1187))

**Upgrading from v1** ([details](./docs/UPGRADING_TO_V3.md#if-youre-upgrading-from-v1))
* Mountpoint runs in a Pod as a non-root user, can use IMDS only if Pods on the node can, and respects `fsGroup`, and the driver tolerates all taints by default.
* Files are owned by UID and GID 1000, not root, by default.
* The v1-only Helm values, such as `node.mountpointInstallPath`, are removed.
* The chart also installs v2's controller and CRD; if you never ran v2, set `supportLegacyPodMounts: false`.

### Notable changes

* **Mountpoint Runner:** one Pod per node runs every Mountpoint process on that node, so mounting a volume no longer waits for a new Pod to be scheduled. The controller now only cleans up what v2 leaves behind: its Mountpoint Pods and attachment records, and, if enabled, its headroom scheduling gate. Once no v2 Mountpoint Pods are left, `supportLegacyPodMounts: false` stops the chart deploying the controller. ([#797](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/797), [#845](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/845), [#1117](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1117), [#1127](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1127), [#1155](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1155))
* **Bounded memory:** `mountpointRunner.memoryLimitStrategy: equalSplit`, the default, gives each Mountpoint process an equal share of the Mountpoint Runner's memory request as its `--memory-target`. `none` leaves `--memory-target` to each PV. See [MOUNTPOINT_RUNNER_CONFIG.md](./docs/MOUNTPOINT_RUNNER_CONFIG.md). ([#952](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/952), [#995](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/995))
* **Mixed fleet:** `additionalDaemonSets` gives groups of nodes their own Mountpoint Runner settings, such as `maxVolumesPerNode`, memory and cache. See [MIXED_FLEET_CONFIG.md](./docs/MIXED_FLEET_CONFIG.md). ([#1015](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1015), [#1060](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1060), [#1099](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1099))
* **Isolation:** each Mountpoint process runs as its own non-root user, with its own credentials and cache directory. The Mountpoint Runner Pod doesn't use the host network and mounts no service account token. ([#968](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/968), [#991](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/991), [#988](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/988), [#957](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/957), [#1095](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1095), [#1132](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1132))
* **Upgrades from v1 and v2:** v1 (systemd) and v2 (Mountpoint Pod) mounts keep working after the upgrade, and their credentials keep being refreshed. Pods move to v3 mounts when they are recreated. ([#905](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/905), [#939](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/939), [#1119](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1119), [#1134](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1134))
* **Upgrades within v3:** the node Pod logs `image mismatch on node …` when its Mountpoint Runner runs a different image, with the steps to update it. ([#1019](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1019), [#1035](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1035), [#1147](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1147))
* **When a Mountpoint Runner stops:** each affected Pod gets a `FailedMount` event, `Mountpoint has stopped; delete and recreate this pod to remount the volume`. ([#1062](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1062), [#1088](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1088))
* **From v1:** Pods on a node that use the same PersistentVolume share one Mountpoint process instead of one per Pod, Mountpoint no longer runs on the host, and its logs go to `kubectl logs`. See [MOUNTPOINT_PROCESS_SHARING.md](./docs/MOUNTPOINT_PROCESS_SHARING.md) and [LOGGING.md](./docs/LOGGING.md).
* Support Mountpoint [version 1.26.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.26.0)
  * Mountpoint is now built and packaged on AL2023, but still uses glibc 2.17. ([#2045](https://github.com/awslabs/mountpoint-s3/pull/2045))
  * Fix the file state after a failed upload. With `--incremental-upload`, a failed `fsync`, or a failed `close` from another process, left the file unusable: later opens, reads, appends and deletes failed. When an upload deferred by a `close` from another process failed, the next `open` failed too, while the writer's `close` reported success. The `open` now sees the file as it was last uploaded. The writer's `close` reports the error. A failed upload of a file in a new directory no longer makes the directory disappear. ([#2071](https://github.com/awslabs/mountpoint-s3/pull/2071))
  * Renaming or deleting a file whose upload was deferred by a `close` from another process, or renaming another file onto it, now completes the upload first instead of failing. ([#2071](https://github.com/awslabs/mountpoint-s3/pull/2071))
  * Reduce the number of threads and file descriptors Mountpoint uses on instances with more than 192 vCPUs. In our testing, this also lowered Mountpoint's CPU usage while maintaining or slightly improving throughput. ([#2083](https://github.com/awslabs/mountpoint-s3/pull/2083))
  * Fix Mountpoint switching to a different AWS credentials source when the one it is using fails. ([#2049](https://github.com/awslabs/mountpoint-s3/pull/2049))
  * Fix the local disk cache (`--cache`) exceeding `--max-cache-size`, or leaving less than 5% of its file system free without `--max-cache-size`, by up to one block per cache write in progress. ([#2041](https://github.com/awslabs/mountpoint-s3/pull/2041))
  * Fix renaming files in directory buckets when the object key of the file, which includes its directories and the `--prefix`, has non-ASCII characters, a newline, a `%` followed by two hexadecimal digits or a space at the start or end. Such renames failed or renamed another file. For example, renaming `a%41b.txt` renamed `aAb.txt` if that file existed. Otherwise the rename failed with "No such file or directory". ([#2077](https://github.com/awslabs/mountpoint-s3/pull/2077))
  * Update the internal S3 client to use the latest release of the AWS Common Runtime (CRT) libraries. ([#2049](https://github.com/awslabs/mountpoint-s3/pull/2049), [#2087](https://github.com/awslabs/mountpoint-s3/pull/2087))

### Other changes

* On a node where the Mountpoint Runner can't run, for example for lack of memory during an upgrade, the driver still unmounts v1 and v2 volumes when their Pods are deleted, and still refreshes their credentials. New mounts on that node fail with `no usable Mountpoint Runner Pod on node <node> yet, so it can't mount new S3 volumes`. ([#1039](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1039))
* If two `s3-csi-node` Pods run on one node, for example from a second Helm release, only one serves the node and the other waits. ([#1069](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1069))
* On Kubernetes 1.33 and later, the CSIDriver sets `nodeAllocatableUpdatePeriodSeconds: 10`, so where the `MutableCSINodeAllocatableCount` feature gate is on, kubelet re-reads the node's volume limit every 10 seconds. ([#1039](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1039))
* `node.updateStrategy` now defaults to `maxUnavailable: 10%`, instead of one node at a time, so `s3-csi-node` rolls out faster. ([#1187](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1187))
* Dead mounts and their credentials, UIDs and cache directories are cleaned up periodically. ([#911](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/911), [#1025](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1025))
* The Mountpoint Runner Pods use the top-level `imagePullSecrets`. ([#1111](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1111))
* The Mountpoint Runner Pods run on the same nodes as the node Pods: they use `node.nodeSelector`, `node.affinity`, `node.tolerations` and `node.tolerateAllTaints`, and have no scheduling settings of their own. ([#945](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/945), [#969](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/969))
* New Helm values: `podAnnotations` for every driver Pod, `node.podAnnotations`, `controller.podAnnotations`, `controller.nodeSelector`, `controller.affinity`, `mountpointRunner.podAnnotations` and `mountpointRunner.podLabels`. ([#1060](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1060))
* Mount errors name the cause and the fix, control characters in logs and errors are escaped, and a volume attribute or mount option with a line break is rejected. ([#1063](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1063), [#1091](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1091))
* The node server rejects target paths that kubelet wouldn't generate, and an unmount whose volume ID doesn't match the mount. `node.kubeletPath` can end with `/`. ([#1158](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1158))
* Updated docs for v3: [ARCHITECTURE.md](./docs/ARCHITECTURE.md), [INSTALL.md](./docs/INSTALL.md), [CONFIGURATION.md](./docs/CONFIGURATION.md), [CACHING.md](./docs/CACHING.md), [LOGGING.md](./docs/LOGGING.md), [METRICS.md](./docs/METRICS.md), [TROUBLESHOOTING.md](./docs/TROUBLESHOOTING.md). ([#1130](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1130), [#1137](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1137), [#1139](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1139), [#1154](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1154), [#1168](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1168))

# v2.10.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.10.0/README.md)

### Notable changes
* Add support for Kubernetes 1.37. ([#981](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/981))
* Add support for Ubuntu 26.04 on Kubernetes 1.35+. ([#980](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/980))
* Drop support for Kubernetes 1.31. ([#1097](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1097), [#1098](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1098))
* Add opt-in `preventPodSchedulingIfMissing` Helm value. On Kubernetes 1.37 and later, it keeps Pods that use S3 volumes off nodes where the CSI Driver doesn't run. It doesn't replace the node startup taint. If you use Cluster Autoscaler, check its requirements first. See the [configuration guide](./docs/CONFIGURATION.md#prevent-scheduling-on-nodes-without-the-driver) for more details. ([#1000](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1000))
* Support Mountpoint [version 1.25.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.25.0) ([#1064](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1064))
  * **Breaking**: Mountpoint now fails to start when `AWS_MAX_ATTEMPTS`, set with the `aws-max-attempts` mount option, is not a positive integer. Previously `0` selected 4 attempts and other invalid values were silently ignored. `aws-max-attempts 1` no longer retries failed S3 requests, and values above 64 no longer prevent Mountpoint from starting. ([#1996](https://github.com/awslabs/mountpoint-s3/pull/1996), [#2010](https://github.com/awslabs/mountpoint-s3/pull/2010))
  * Mountpoint now detects the EC2 instance type from the instance's DMI tables before querying IMDS. Where IMDS is not reachable from the Mountpoint Pods (for example, with an IMDS hop limit of 1), the default target throughput now matches the instance's network bandwidth instead of falling back to 10 Gbps. This can increase memory and network usage; use the `maximum-throughput-gbps 10` mount option to keep the previous target. ([#2006](https://github.com/awslabs/mountpoint-s3/pull/2006))
  * Fix files and directories created through Mountpoint being reported as missing after an earlier lookup of the same name failed, when negative metadata caching is enabled (`metadata-ttl` or `negative-metadata-ttl`). ([#1985](https://github.com/awslabs/mountpoint-s3/pull/1985))
  * Fix existing directories appearing as missing, and directory listings ending early, when S3 returns an empty page of listing results. ([#1954](https://github.com/awslabs/mountpoint-s3/pull/1954), [#2023](https://github.com/awslabs/mountpoint-s3/pull/2023))
  * Fix a deadlock that could make the file system hang when the kernel forgets a file or directory while another file in the same directory is renamed, or while the directory is opened for listing with files still being written in it. ([#1995](https://github.com/awslabs/mountpoint-s3/pull/1995))
  * Make `incremental-upload` consistently check for concurrent writes when appending (i.e. without `O_TRUNC`), even at offset 0. Previously, appending to an existing empty object could silently overwrite another writer's changes instead of failing with `EIO`. ([#1970](https://github.com/awslabs/mountpoint-s3/pull/1970))
  * Add the AWS European Sovereign Cloud (`aws-eusc`) partition to the STS credential provider, resolving IRSA authentication issues in that partition. ([awslabs/aws-c-auth#309](https://github.com/awslabs/aws-c-auth/pull/309))
* Ignore `aws-max-attempts` mount option values that are not positive integers, and log a warning. Mountpoint fails to start with them since v1.25.0; with the value ignored, it uses its default number of attempts, as before. ([#1064](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1064))
* Fix workload Pods staying scheduling-gated when they also use a non-S3 PVC with `WaitForFirstConsumer` volume binding. This only affects clusters with `experimental.reserveHeadroomForMountpointPods` enabled, where the controller's RBAC now also grants read access to StorageClasses. ([#856](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/856) by @Kathir163)
* Fix a race between dangling mount cleanup and other operations on the same Mountpoint Pod ([#818](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/818) by @guessi)
* Use the node driver registrar's `/healthz` endpoint for its liveness probe ([#1049](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1049))
* Update Go to 1.27.4 ([#1052](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1052))
* Update sidecar images to csi-node-driver-registrar:v2.18.0-eksbuild.6 and livenessprobe:v2.20.0-eksbuild.6 ([#1075](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1075))

# v2.9.2

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.9.2/README.md)

### Notable changes
* Update Go to 1.27.3 ([#1011](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1011))
* Update sidecar images to csi-node-driver-registrar:v2.18.0-eksbuild.4 and livenessprobe:v2.20.0-eksbuild.4 ([#1016](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1016), [#1018](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1018))

# v2.9.1

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.9.1/README.md)

### Notable changes
* Log the reason when the controller deletes a MountpointS3PodAttachment ([#998](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/998))
* Update Go to 1.27.2 ([#997](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/997))
* Update sidecar images to csi-node-driver-registrar:v2.18.0-eksbuild.1 and livenessprobe:v2.20.0-eksbuild.1 ([#1002](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1002))

# v2.9.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.9.0/README.md)

### Notable changes
* Add `controller.replicaCount` to helm ([#902](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/902) by @iamhaseebn)
* Improve dead mount health check ([#921](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/921) by @wxy-phylo)
* Fix reconciler not updating mount creation expectations when a mount is quickly unmounted ([#917](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/917) by @saikpr)
* Delete already-empty S3PAs in stale cleaner ([#976](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/976) by @tadiwa-aizen)
* Update sidecar images to csi-node-driver-registrar:v2.17.0-eksbuild.7 & livenessprobe:v2.19.0-eksbuild.7 ([#965](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/965))
* Update Go to 1.27.1 ([#964](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/964))
* Support Mountpoint [version 1.24.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.24.0) ([#922](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/922))
  * Mountpoint now supports setting a target for total memory usage via the `--memory-target` CLI argument. This target is not a guaranteed limit but Mountpoint manages the memory available for data buffers to stay within the target: under memory pressure it slows down I/O, reclaims buffers it no longer needs and reduces prefetching. See [the configuration documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#configuring-memory-usage). ([#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * **Breaking**: Mountpoint now limits how many files can be open for writing at the same time, derived from `--memory-target` and `--write-part-size`. Once the limit is reached, opening a file for writing fails with `ENOMEM` until an existing write file handle is closed. See [the configuration documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#maximum-number-of-files-open-for-writing) for how the limit is calculated. ([#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * Mountpoint now fails at startup if `--read-part-size` exceeds the memory available for data buffers and `--memory-target` was set explicitly. If the memory target is the default, the read part size is reduced to fit and a warning is logged instead. ([#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * Add experimental metrics for observing memory pressure: `experimental.pool.allocation_queue_depth`, `experimental.pool.allocation_queue_wait`, `experimental.mem.cursor_resets`, `experimental.mem.seek_window_resets`, and `experimental.fs.write_handle_limit_exceeded`. See [the metrics documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/METRICS.md). ([#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * Change memory pool metrics in logs. `pool.reserved_bytes` is replaced by `pool.acquired_bytes` and `pool.bytes_in_use`, `pool.allocated_bytes` and `pool.allocate_latency_us` are new, and the `size` dimension on `pool.allocated_pages`, `pool.empty_pages`, `pool.slack_bytes` and `pool.trim_pages` is renamed to `buffer_size`. ([#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * Fix cgroup memory limit detection for inherited limits from parent slices. ([#1933](https://github.com/awslabs/mountpoint-s3/pull/1933))

# v2.8.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.8.0/README.md)

### Notable changes
* Removed support for AL2, and Ubuntu 22.04.
* Drop support for Kubernetes 1.30.
* Add an OS selector to Mountpoint pods ([#895](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/895))
* Grant event permissions for leader election ([#893](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/893))
* Do not delete S3 Pod Attachments when workloads are running and terminating ([#842](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/842))
* Update Go to 1.26.6 ([#909](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/909))
* Update sidecar images to csi-node-driver-registrar:v2.17.0-eksbuild.5 & livenessprobe:v2.19.0-eksbuild.5 ([#910](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/910))
* Support Mountpoint [version 1.23.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.23.0) ([#868](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/868))
  * Add support for CRC64NVME full-object checksums on uploads. The `--upload-checksums` argument now accepts `crc64nvme` in addition to the existing `crc32c` and `off` values. ([#1838](https://github.com/awslabs/mountpoint-s3/pull/1838))
  * Add `--infer-content-type` flag to infer the `Content-Type` of new objects based on their file extension instead of using the default `binary/octet-stream`. ([#1790](https://github.com/awslabs/mountpoint-s3/pull/1790))
  * Fix credential resolution when using a source profile with STS Web Identity. ([#1889](https://github.com/awslabs/mountpoint-s3/pull/1889))
  * Fix memory limiter ignoring container cgroup memory limits, which could cause out-of-memory issues in memory-constrained containers. ([#1806](https://github.com/awslabs/mountpoint-s3/pull/1806))
  * Reduce peak memory usage of incremental (append) uploads by removing an unnecessary buffer copy in the internal S3 client. ([#1882](https://github.com/awslabs/mountpoint-s3/pull/1882))
  * Add additional debug information to FUSE operation logs including the ID of the process triggering the file system operation. ([#1718](https://github.com/awslabs/mountpoint-s3/pull/1718))

# v2.7.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.7.0/README.md)

### Notable changes
* Add controller leader election to prevent duplicate MountpointS3PodAttachment resources from being created during controller rolling updates, when the old and new controller pods briefly co-exist. ([#814](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/814))
* Update Go to 1.26.4. ([#823](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/823))
* Update csi-node-driver-registrar to v2.17.0-eksbuild.2 and livenessprobe to v2.19.0-eksbuild.2. ([#824](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/824))

# v2.6.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.6.0/README.md)

### Notable changes
* Add proxy support via `HTTPS_PROXY` and `NO_PROXY` volume attributes. ([#663](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/663))
* Update container base image from Amazon Linux 2 to Amazon Linux 2023. ([#753](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/753))
* Fix reconciler getting stuck when duplicate `MountpointS3PodAttachments` exist by deleting empty duplicates. ([#799](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/799))
* Support Mountpoint [version 1.22.3](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.22.3) ([#795](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/795))
  * Improve error message when S3 Express session creation fails. ([#1793](https://github.com/awslabs/mountpoint-s3/pull/1793))
  * Update the internal S3 client to use the latest release of the AWS Common Runtime (CRT) libraries. ([#1819](https://github.com/awslabs/mountpoint-s3/pull/1819))

# v2.5.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.5.0/README.md) 

### Notable changes
* Add graceful pod eviction to ensure proper termination order. Mountpoint pods now remain active until all workload pods using the volume have terminated, preventing "Transport endpoint is not connected" errors. ([#693](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/693))
* Forward `CacheEmptyDirSizeLimit` to Mountpoint as `--max-cache-size` when using `emptyDir` cache with the default storage medium. This fixes issues where Mountpoint cache usage would go over `CacheEmptyDirSizeLimit` and cause eviction of the Mountpoint pod. ([#743](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/743))
* Add `cluster-autoscaler.kubernetes.io/daemonset-pod: "true"` annotation to Mountpoint Pods to prevent Cluster Autoscaler scale-down blocking. This resolves an issue where Cluster Autoscaler treated MP pods as non-replicated singleton pods, preventing node scale-down. ([#675](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/675))
* Drop support for Kubernetes 1.29. ([#721](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/721))
* Add `podLabels` configuration to Helm chart values. ([#714](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/714))
* Add fallback logic for SA tokens via CSI secrets field. ([#728](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/728))
* Headroom: Prevent premature workload pod ungating when PVC is unbound. ([#708](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/708))
* Use hard-coded kubelet path for s3-plugin container. ([#656](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/656))
* Support Mountpoint [version 1.22.2](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.22.2) ([#755](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/755))
  * Update the internal S3 client to use the latest release of the AWS Common Runtime (CRT) libraries. ([#1778](https://github.com/awslabs/mountpoint-s3/pull/1778))

# v2.4.1

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.4.1/README.md) 

* Support Mountpoint [version 1.22.1](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.22.1) ([#733](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/733))
  * Fix a race condition where concurrent operations after closing a truncated file could result in I/O errors on subsequent reads. The issue was introduced in v1.22.0. ([#1781](https://github.com/awslabs/mountpoint-s3/pull/1781))
  * Fix incorrect validation of default data cache limit which would cause Mountpoint to preserve less than 5% of available space ([#1779](https://github.com/awslabs/mountpoint-s3/pull/1779))
* Update go to 1.26.0 and run go fix ([#731](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/731))
* Update csi-node-driver-registrar and livenessprobe sidecar versions for release 2.4 branch ([#739](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/739))

# v2.4.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.4.0/README.md)

### Notable changes
* Support Mountpoint [version 1.22.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.22.0)
  * Breaking Change: Address an issue where opening a file for reading/writing immediately after the file had been closed would occasionally fail. Since this release, opening a new file handle after close will succeed and trigger the completion of a deferred upload if required. As a consequence, duplicate references to the closed file handle will become invalid and read or write operations on them will fail. See [this section in the semantics documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/SEMANTICS.md#close-and-re-open) for details. ([#1704](https://github.com/awslabs/mountpoint-s3/pull/1704))
  * Add metric to track cache hit rate in logs. ([#1716](https://github.com/awslabs/mountpoint-s3/pull/1716))
  * Remove redundant cache metrics in logs. ([#1716](https://github.com/awslabs/mountpoint-s3/pull/1716), [#1721](https://github.com/awslabs/mountpoint-s3/pull/1721))
  * Update cache metrics for consistency. ([#1721](https://github.com/awslabs/mountpoint-s3/pull/1721), [#1738](https://github.com/awslabs/mountpoint-s3/pull/1738))
  * Add cache metrics for OTLP export. ([#1724](https://github.com/awslabs/mountpoint-s3/pull/1724))
* Migrate CSI sidecar images in Helm chart values to `public.ecr.aws/csi-components` registry and update sidecar versions. ([#705](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/705))

# v2.3.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.3.0/README.md)

### Notable changes
* Add `mountpointPod.createNamespace` flag to Helm chart to control namespace creation behavior. ([#580](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/580))
* Fix prefix parsing for S3 bucket prefixes in volume configurations. ([#658](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/658))
* Fix bug where workloads sharing a Mountpoint Pod could wait indefinitely if the first workload terminates before pod attachment is created. ([#652](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/652))
* Update minimum Kubernetes version for Helm chart to 1.29.0. ([#640](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/640))

# v2.2.2

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.2.2/README.md)

* When installing via Kustomize, or when installing via Helm on OpenShift clusters (including ROSA), rollback bug fix for where writes to an open file interacting with multiple processes would complete early and result in failed writes.
  ([#667](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/667))

# v2.2.1

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.2.1/README.md)

* Fix bug where writes to an open file interacting with multiple processes would complete early and result in failed writes.
  This change updates the node daemonset to run in host PID namespace.
  ([#632](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/632))

# v2.2.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.2.0/README.md)

### Notable changes
* Support Mountpoint [version 1.21.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.21.0)
  * Mountpoint for Amazon S3 adds support for exporting metrics using OTel Protocol. See [METRICS documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/METRICS.md). ([1685](https://github.com/awslabs/mountpoint-s3/pull/1685))
  * Change default logging level from WARN to INFO to improve visibility of Mountpoint operational messages. ([#1605](https://github.com/awslabs/mountpoint-s3/pull/1605), [#1668](https://github.com/awslabs/mountpoint-s3/pull/1668))
  * Change FUSE and S3 request metric names in logs. ([#1630](https://github.com/awslabs/mountpoint-s3/pull/1630), [#1653](https://github.com/awslabs/mountpoint-s3/pull/1653))
  * Change metric logging format to add metric units. ([#1677](https://github.com/awslabs/mountpoint-s3/pull/1677))
  * Fixed "file does not exist" errors during concurrent directory listing operations. ([#1648](https://github.com/awslabs/mountpoint-s3/pull/1648))

# v2.1.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.1.0/README.md)

### Notable changes
* Add removal of node `s3.csi.aws.com/agent-not-ready` taint after the CSI driver completes registration with kubelet for readiness detection. See the [configuration guide](./docs/CONFIGURATION.md#configure-node-startup-taint) for more details
* Fixed Mountpoint Pod creation failures with long volume handles by moving volumeID and PV name to annotations. ([#585](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/585))
* Added cleanup of stale Headroom Pods in StaleAttachmentCleaner when workload pods no longer exist or are past scheduling. ([#560](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/560))
* Improved selectableFields detection by querying CRD definition at runtime instead of relying on Kubernetes version checks. ([#557](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/557))
* Fixed Kubernetes compatibility warnings by conditionally including selectableFields based on cluster version and added server-side manifest validation. ([#554](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/554))
* Support Mountpoint [version 1.20.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.20.0)
  * Adopt a unified memory pool to reduce overall memory usage. ([mountpoint-s3#1511](https://github.com/awslabs/mountpoint-s3/pull/1511))
  * Log messages now include the thread ID that logged the message, like "ThreadId(01)", after the level. ([mountpoint-s3#1460](https://github.com/1460))awslabs/mountpoint-s3/pull/
  * Fix issue preventing incremental upload to handle very large write part sizes. ([mountpoint-s3#1538](https://github.com/awslabs/mountpoint-s3/pull/1538))
  * Fix race condition that could cause Mountpoint to panic on unlink. ([mountpoint-s3#1596](https://github.com/awslabs/mountpoint-s3/pull/1596))
  * Downgrade ioctl operation logging level from WARN to DEBUG to reduce log noise. ([mountpoint-s3#1598](https://github.com/awslabs/mountpoint-s3/pull/1598))

# v2.0.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.0.0/README.md)

### Breaking changes
See [Mountpoint for Amazon S3 CSI Driver v2](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/504) for new features, and [Upgrading Mountpoint for Amazon S3 CSI Driver from v1 to v2](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2.0.0/docs/UPGRADING_TO_V2.md) for more details on breaking changes and necessary steps for upgrading to v2.

# v1.16.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.16.0/README.md)

### Notable changes
* Support Mountpoint [version 1.25.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.25.0)
  * Amazon Linux 2 reached end of support on June 30, 2026, and Mountpoint is no longer tested on it (1.25.0, [#2033](https://github.com/awslabs/mountpoint-s3/pull/2033)). The `mount-s3` bundled with the CSI Driver still runs on Amazon Linux 2 hosts.
  * Breaking change (1.25.0): Mountpoint fails to start when `AWS_MAX_ATTEMPTS`, set with the `aws-max-attempts` mount option, is not a positive integer. Previously `0` selected 4 attempts and other invalid values were silently ignored. `aws-max-attempts 1` no longer retries failed S3 requests, and values above 64 no longer prevent Mountpoint from starting. ([#1996](https://github.com/awslabs/mountpoint-s3/pull/1996), [#2010](https://github.com/awslabs/mountpoint-s3/pull/2010))
  * Mountpoint detects the EC2 instance type from the instance's DMI tables before querying IMDS (1.25.0). Where IMDS is disabled or unreachable, the default target throughput now matches the instance's network bandwidth instead of falling back to 10 Gbps. This can increase memory and network usage; use the `maximum-throughput-gbps 10` mount option to keep the previous target. ([#2006](https://github.com/awslabs/mountpoint-s3/pull/2006))
  * Breaking change (1.22.0): Opening a new file handle after close now succeeds and triggers completion of a deferred upload if required; duplicate references to the closed file handle become invalid. See SEMANTICS.md#close-and-re-open. ([mountpoint-s3#1704](https://github.com/awslabs/mountpoint-s3/pull/1704))
  * Breaking change (1.24.0): Mountpoint limits how many files can be open for writing at the same time, derived from `--memory-target` and `--write-part-size`; beyond the limit `open()` for write fails with `ENOMEM`. See CONFIGURATION.md#maximum-number-of-files-open-for-writing. ([mountpoint-s3#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * Add `--memory-target` to set a target for total memory usage (1.24.0). Mountpoint now fails at startup if `--read-part-size` exceeds the memory available for data buffers and `--memory-target` was set explicitly; with the default target the read part size is reduced with a warning. ([mountpoint-s3#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * The default memory target now respects cgroup memory limits (1.23.0, [#1806](https://github.com/awslabs/mountpoint-s3/pull/1806)), including limits inherited from parent slices (1.24.0, [#1933](https://github.com/awslabs/mountpoint-s3/pull/1933)).
  * Adopt a unified memory pool to reduce overall memory usage (1.20.0, [#1511](https://github.com/awslabs/mountpoint-s3/pull/1511)).
  * Change default logging level from WARN to INFO (1.21.0, [#1605](https://github.com/awslabs/mountpoint-s3/pull/1605), [#1668](https://github.com/awslabs/mountpoint-s3/pull/1668)). Log lines now include the thread ID (1.20.0, [#1460](https://github.com/awslabs/mountpoint-s3/pull/1460)); FUSE/S3 request metric names and format changed (1.21.0, [#1630](https://github.com/awslabs/mountpoint-s3/pull/1630), [#1653](https://github.com/awslabs/mountpoint-s3/pull/1653), [#1677](https://github.com/awslabs/mountpoint-s3/pull/1677)); cache metrics changed (1.22.0, [#1716](https://github.com/awslabs/mountpoint-s3/pull/1716), [#1721](https://github.com/awslabs/mountpoint-s3/pull/1721), [#1738](https://github.com/awslabs/mountpoint-s3/pull/1738)); memory pool metrics renamed (`pool.reserved_bytes` -> `pool.acquired_bytes`/`pool.bytes_in_use`, `size` dimension -> `buffer_size`) (1.24.0, [#1936](https://github.com/awslabs/mountpoint-s3/pull/1936)).
  * Add OTLP metrics export via `--otlp-endpoint` (1.21.0, [#1685](https://github.com/awslabs/mountpoint-s3/pull/1685)).
  * Add `--infer-content-type` (1.23.0, [#1790](https://github.com/awslabs/mountpoint-s3/pull/1790)) and `crc64nvme` for `--upload-checksums` (1.23.0, [#1838](https://github.com/awslabs/mountpoint-s3/pull/1838)).
  * Support `NO_PROXY` (1.20.0, [#1520](https://github.com/awslabs/mountpoint-s3/pull/1520)).
  * Fixes: incremental upload with very large write part sizes ([#1538](https://github.com/awslabs/mountpoint-s3/pull/1538)), panic on unlink race ([#1596](https://github.com/awslabs/mountpoint-s3/pull/1596)), "file does not exist" during concurrent listing ([#1648](https://github.com/awslabs/mountpoint-s3/pull/1648)), I/O errors after closing a truncated file ([#1781](https://github.com/awslabs/mountpoint-s3/pull/1781)), default data cache limit validation ([#1779](https://github.com/awslabs/mountpoint-s3/pull/1779)), STS Web Identity with source profile ([#1889](https://github.com/awslabs/mountpoint-s3/pull/1889)); reduced append-upload memory ([#1882](https://github.com/awslabs/mountpoint-s3/pull/1882)); CRT updates ([#1778](https://github.com/awslabs/mountpoint-s3/pull/1778), [#1819](https://github.com/awslabs/mountpoint-s3/pull/1819)).
  * Fixes (1.25.0): new files reported as missing with negative metadata caching ([#1985](https://github.com/awslabs/mountpoint-s3/pull/1985)), directories appearing as missing and listings ending early on empty S3 listing pages ([#1954](https://github.com/awslabs/mountpoint-s3/pull/1954), [#2023](https://github.com/awslabs/mountpoint-s3/pull/2023)), a file system hang on concurrent forget and rename or listing ([#1995](https://github.com/awslabs/mountpoint-s3/pull/1995)), `incremental-upload` not detecting concurrent writes when appending at offset 0 ([#1970](https://github.com/awslabs/mountpoint-s3/pull/1970)).
* Ignore `aws-max-attempts` mount option values that are not positive integers, and log a warning. Mountpoint fails to start with them since v1.25.0; with the value ignored, it uses its default number of attempts, as before.
* Add support for Kubernetes 1.37. ([#1055](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1055))
* Add support for Ubuntu 24.04, and Ubuntu 26.04 on Kubernetes 1.35+. ([#1046](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1046), [#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053), [#1056](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1056))
* Drop support for Kubernetes 1.25 to 1.30. The Helm chart now requires Kubernetes 1.31 or later. ([#775](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/775), [#874](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/874))
* Deprecate Amazon Linux 2, Ubuntu 20.04 and Ubuntu 22.04. ([#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053))
* Update container base image from Amazon Linux 2 to Amazon Linux 2023. ([#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053))
* Migrate CSI sidecar images in Helm chart values to `public.ecr.aws/csi-components` registry, and update sidecar images to csi-node-driver-registrar:v2.18.0-eksbuild.6 and livenessprobe:v2.20.0-eksbuild.6. ([#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053), [#1079](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1079))
* Update Go to 1.27.4 and Go dependencies with known vulnerabilities. ([#1045](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1045), [#1079](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1079))

# v1.15.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.15.0/README.md)

### Notable changes
* Support Mountpoint [version 1.19.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.19.0)
  * Mountpoint for Amazon S3 adds support for renaming files using the RenameObject API when mounting directory buckets in S3 Express One Zone. ([mountpoint-s3#1468](https://github.com/awslabs/mountpoint-s3/pull/1468))
* Re-create dbus connection to systemd when connection is lost. ([#512](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/512))

# v1.14.1

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.14.1/README.md)

### Notable changes
* Support Mountpoint [version 1.16.2](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.16.2)
  * Address an issue introduced in v1.16.0 (with CSI Driver v1.14.0) that could affect throughput and memory usage in workloads with many concurrent random read operations. ([mountpoint-s3#1355](https://github.com/awslabs/mountpoint-s3/pull/1355))

# v1.14.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.14.0/README.md)

### Notable changes
* Support Mountpoint [version 1.16.1](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.16.1)
  * __Breaking change:__ The logging target used by a significant amount of Mountpoint code has changed. Some logs originally written under the `mountpoint_s3` target are now written under `mountpoint_s3_fs`. You may need to update any code configuring or filtering logging. ([mountpoint-s3#1304](https://github.com/awslabs/mountpoint-s3/pull/1304))
  * Mountpoint for Amazon S3 adds support for S3 Access Points for directory buckets in AWS Dedicated Local Zones. ([aws-c-s3#502](https://github.com/awslabs/aws-c-s3/pull/502))
  * Address an issue in GetObject requests that could result in read operations to fail. ([mountpoint-s3#1334](https://github.com/awslabs/mountpoint-s3/pull/1334))
* Ensure `util.ReplaceFile` is safe to call concurrently ([#421](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/421)) (Fixes [#418](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/418))

# v1.13.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.13.0/README.md)

### Notable changes
* Add a more robust check for corrupted mounts ([#401](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/401))
* Support Mountpoint [version 1.15.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.15.0)
  * __Breaking change:__ CLI flags `--sse` and `--sse-kms-key-id` are now applied to object uploads to the xz cache. ([mountpoint-s3#1257](https://github.com/awslabs/mountpoint-s3/pull/1257))
  * Add a new command-line argument `--negative-metadata-ttl` to independently set the time-to-live (TTL) for cached negative entries. ([mountpoint-s3#1246](https://github.com/awslabs/mountpoint-s3/pull/1246))
  * Add support for appending to objects originally uploaded with a CRC64-NVME checksum. ([mountpoint-s3#1235](https://github.com/awslabs/mountpoint-s3/pull/1235))

# v1.12.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.12.0/README.md)

### Notable changes
* Add `HostToContainer` mount propagation, replacing the previous method of reading mount points via `/host/proc/mounts`. ([#321](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/321))
* Support Mountpoint [version 1.14.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.14.0)
  * Fix an issue where an interrupt during readdir syscall leads to an error. ([mountpoint-s3#965](https://github.com/awslabs/mountpoint-s3/pull/965))
  * Fix an issue where the source bucket of a shared cache block was not correctly validated. ([mountpoint-s3#1208](https://github.com/awslabs/mountpoint-s3/pull/1208))

# v1.11.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.11.0/README.md)

### Notable changes
* Support Mountpoint [version 1.13.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.13.0)
  * Mountpoint now supports AWS Dedicated Local Zones. ([awslabs/aws-c-s3#465](https://github.com/awslabs/aws-c-s3/pull/465))
  * Mountpoint now offers a new command-line flag `--incremental-upload`, available when mounting directory buckets in S3 Express One Zone.
    When set, Mountpoint will perform all uploads incrementally and support appending to existing objects. ([mountpoint-s3#1165](https://github.com/awslabs/mountpoint-s3/pull/1165))
  * Mountpoint now offers a new command-line argument `--cache-xz <BUCKET>` which enables caching of object content to the specified bucket on S3 Express One Zone.
    To get started, see the [shared cache section of the configuration documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#shared-cache).
    ([mountpoint-s3#1145](https://github.com/awslabs/mountpoint-s3/pull/1145))
  * Mountpoint now implements statfs to report non-zero synthetic values.
    This may unblock applications which rely on verifying there is available space before creating new files. ([mountpoint-s3#1118](https://github.com/awslabs/mountpoint-s3/pull/1118))

# v1.10.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.10.0/README.md)

### Notable changes
* Support Mountpoint version 1.10.0, including adaptive prefetching for better memory utilization

# v1.9.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.9.0/README.md)

### Notable changes
* Add support for pod-level authentication in volumes ([#111](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/111))
  * See documentation for this feature in the [configuration documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.9.0/docs/CONFIGURATION.md)
* Support Mountpoint [version 1.9.1](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.9.1)
  * Add AWS ISO partitions to STS credential provider, resolving IRSA authentication issues. ([awslabs/aws-c-auth#253](https://github.com/awslabs/aws-c-auth/pull/253))
  * Mountpoint now offers multi-nic configuration. See the Mountpoint documentation for details.
  * Customers may experience improvements in bandwidth usage when reading multiple files concurrently and reduced memory consumption.


# v1.8.1
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.8.1/README.md)

### Notable changes
* Pass long-term AWS credentials via file ([#252](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/252))

# v1.8.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.8.0/README.md)

### Notable changes
* Support Mountpoint [version 1.8.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.8.0),
  * Mountpoint now offers two new command-line arguments `--read-part-size <SIZE>` and `--write-part-size <SIZE>` which allow to specify different part sizes to be used when reading and writing respectively. ([mountpoint-s3#949](https://github.com/awslabs/mountpoint-s3/pull/949))
  * Fix issue where empty environment variables for STS web identity credentials could cause segmentation fault. ([mountpoint-s3#963](https://github.com/awslabs/mountpoint-s3/pull/963))
* Add retry to reading `/proc/mounts` ([#234](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/234))
* Add Kubernetes version to user-agent ([#224](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/224))

# v1.7.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.7.0/README.md)

### Notable changes
* Support Mountpoint [version 1.7.2](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.7.2), including the ability to configure the metadata cache independently of data caching, changes to default metadata TTLs when using `--cache` flag, the option to disable additional checksums for S3 implementations not supporting them, and other changes
* Support configuring `/proc/mounts` path ([#191](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/191))

# v1.6.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.6.0/README.md)

### Notable changes
* Support Mountpoint [version 1.6.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.6.0), including configurable retries and sse-kms support

# v1.5.1
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.5.0/README.md)

### Notable changes
* Support Mountpoint [version 1.5.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.5.0), including negative caching

# v1.4.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.4.0/README.md)

### Notable changes
* Support Bottlerocket OS ([#86](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/86))
* Support customizing tolerations ([#109](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/109))

# v1.3.1
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.3.1/README.md)

### Notable changes
* Support Mountpoint [version 1.4.1](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.4.1) which is a patchfix for a critical bug

# v1.3.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.3.0/README.md)

### Notable changes
* Support Mountpoint [version 1.4.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.4.0) which supports file overwrite ([#139](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/139))

# v1.2.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.2.0/README.md)

### Notable changes
* Support Mountpoint version 1.3.2 ([#121](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/121))
* Make helm charts more configurable ([#116](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/116))

# v1.1.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.1.0/README.md)

### Notable changes
* Support Mountpoint version 1.3.1 which supports S3 Express One Zone ([#90](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/90))

# v1.0.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.0.0/README.md)

### Notable changes
* Initial release to support using [Mountpoint for Amazon S3](https://github.com/awslabs/mountpoint-s3) to mount S3 buckets as a persistent volume in your kubernetes cluster
    * Mountpoint Version: 1.1.1
* Add support for Static Provisioning ([#2](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/2), [#4](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/4))
* Add helm install  ([#8](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/8))
