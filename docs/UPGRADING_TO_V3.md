# Upgrading Mountpoint for Amazon S3 CSI Driver to v3

In v3, every Mountpoint process on a node runs in one Mountpoint Runner Pod, `s3-csi-mountpoint-runner`, instead of in a Mountpoint Pod per volume. See [ARCHITECTURE.md](ARCHITECTURE.md). This guide covers:

- [Upgrading from v1 or v2 to v3](#upgrading-from-v1-or-v2-to-v3)
- [Rolling back to v2 or v1](#rolling-back-to-v2-or-v1)
- [Upgrading PVs that use the cache](#upgrading-pvs-that-use-the-cache), and [workloads that use v2's headroom scheduling gate](#upgrading-workloads-that-use-v2s-headroom-scheduling-gate)

To upgrade from one v3 release to another, roll back to an earlier v3 release, or change the configuration of v3, see [UPGRADING.md](UPGRADING.md).

## Upgrading from v1 or v2 to v3

### Before you upgrade

These breaking changes apply whether you upgrade from v1 or v2. Check each one against your cluster, and make the changes it needs before you upgrade. Then read the section for the version you're upgrading from: [If you're upgrading from v2](#if-youre-upgrading-from-v2) or [If you're upgrading from v1](#if-youre-upgrading-from-v1).

#### Resources and scheduling

- **Every node reserves room for the Mountpoint Runner.** The Mountpoint Runner Pod reserves its memory and CPU on every node that runs the driver, 4Gi and 500m by default, whether or not any S3 volume is mounted. It is `system-node-critical`, so on a node without that much free room the scheduler preempts lower-priority Pods to make room for it, including on nodes that mount no S3 volume. Check each node's free room before you upgrade, for example under `Allocated resources` in `kubectl describe node`. Size it for your nodes and workloads with [MOUNTPOINT_RUNNER_CONFIG.md](MOUNTPOINT_RUNNER_CONFIG.md). To give different nodes different settings, see [MIXED_FLEET_CONFIG.md](MIXED_FLEET_CONFIG.md), and make sure no node matches more than one pair, including the default pair.
- **Each node mounts a limited number of S3 volumes,** 4 by default. The scheduler doesn't place a Pod on a node if its S3 volumes would take the node over the limit, so a Pod with more S3 volumes than the limit stays `Pending` once it's recreated on v3. Set the limit with `mountpointRunner.maxVolumesPerNode`. With the default `memoryLimitStrategy: equalSplit`, the Mountpoint Runner's memory request is split between the volumes, and Helm rejects a split below 512 MiB per volume, so to raise the limit, raise `mountpointRunner.resources.requests.memory` too, and the cache size if you set one. See [Limit S3 volumes per node](MOUNTPOINT_RUNNER_CONFIG.md#limit-s3-volumes-per-node-maxvolumespernode).
- **New nodes need the startup taint.** Without it, the scheduler can place more S3 volumes on a new node than its limit, and the Pods past the limit stay in `ContainerCreating`. Add `s3.csi.aws.com/agent-not-ready` to your node groups or Karpenter NodePools before you upgrade; see [Configure node startup taint](CONFIGURATION.md#configure-node-startup-taint) and [AUTOSCALING.md](AUTOSCALING.md). Two things to check:
  - The driver removes the taint only once the node's Mountpoint Runner is running. A node where it can't run, for example because it's too small for the Mountpoint Runner or its cache volume can't be provisioned, keeps the taint and takes no workloads.
  - If your node group also applies the taint to nodes already running, they keep it until their `s3-csi-node` Pod restarts, because `s3-csi-node` watches for the taint only for 10 minutes after it starts. The upgrade restarts `s3-csi-node`, so add the taint just before you upgrade, and use `NoSchedule` on those node groups so that their running Pods aren't evicted in the meantime.
- **The driver doesn't run on EKS Auto Mode's built-in `system` NodePool.** As with Fargate and hybrid nodes, the default `node.affinity` now skips it. Pods that use S3 volumes need to run on other nodes.
- **EKS Auto Mode's built-in `general-purpose` NodePool can't carry the startup taint,** so on its new nodes, Pods past the volume limit can stay in `ContainerCreating`. Run Pods that use S3 volumes on your own NodePool with the taint; see [AUTOSCALING.md](AUTOSCALING.md#karpenter).

#### Volumes and Mountpoint process sharing

- **Pods that use a PersistentVolume on a node need the same settings, or they wait.** Pods on a node share one Mountpoint process per PersistentVolume, and only if they use the same mount options, read-only access, authentication source and `fsGroup`, and, with pod-level credentials, the same namespace, service account and IAM role. v2 started a separate Mountpoint Pod for a Pod with different settings. v3 doesn't: the Pod waits in `ContainerCreating` until the other Pods using that PersistentVolume on the node are gone. The wait also applies after you edit a PersistentVolume's `mountOptions`, or a service account's `eks.amazonaws.com/role-arn` annotation, on nodes where Pods still use the old values, so a rolling update can stall. Use a separate PersistentVolume for Pods that need different settings. See [MOUNTPOINT_PROCESS_SHARING.md](MOUNTPOINT_PROCESS_SHARING.md).
- **v3 rejects a second PersistentVolume with the same `volumeHandle` on a node.** v1 and v2 mounted both. In v3, the second fails to mount with an error saying the `volumeHandle` is already used on the node by another PersistentVolume, so give each PersistentVolume its own `volumeHandle`. A PersistentVolume recreated under the same name with a new `volumeHandle` doesn't share the old one's mount.
- **PVs no longer set their Mountpoint's resources or service account.** v3 ignores the `mountpointContainerResources*` and `mountpointPodServiceAccountName` volume attributes. Each volume's memory comes from the Mountpoint Runner's memory request and `mountpointRunner.memoryLimitStrategy`, and with the default `equalSplit`, a `--memory-target` in a PV's `mountOptions` is ignored too, with a warning in the Mountpoint Runner log. See [MOUNTPOINT_RUNNER_CONFIG.md](MOUNTPOINT_RUNNER_CONFIG.md).
- **Volume attributes and mount options can't contain a line break.** A PV with one fails to mount with `Invalid volume attribute` or `Invalid mount option`.
- **The cache is one volume per node, and there's none by default.** v3 ignores the cache type, size and StorageClass a PV asks for, and uses its node's cache volume, set in `mountpointRunner.cache`. The chart sets no cache by default, so a PV that asks for one fails to mount with `has no cache volume` until you set it, and a cache added later reaches a node only when its Mountpoint Runner Pod is replaced: set it in the values you upgrade with. The cache volume must let root change file ownership, so NFS with `root_squash` and EFS access points don't work. If your PVs cache, follow [Upgrading PVs that use the cache](#upgrading-pvs-that-use-the-cache).

#### Installation and upgrades

- **Don't upgrade with `helm upgrade --reuse-values`.** It renders the v3 chart on your v1 or v2 values without v3's defaults, so the chart fails on the missing `mountpointRunner` values. Setting only the values its errors name leaves `supportLegacyPodMounts` unset, which turns off support for v2 mounts: the chart deploys no controller, and the driver stops refreshing those mounts' credentials. Pass your values file, as in [Upgrade](#upgrade).
- **After the upgrade, a node's Mountpoint Runner changes only when its Pod is replaced.** The upgrade creates the Mountpoint Runner Pods, so this applies to later v3 releases and configuration changes: the Mountpoint Runner uses the `OnDelete` update strategy, so they reach a node only when its Mountpoint Runner Pod is replaced. Changing the `node` placement values or tolerations, the `additionalDaemonSets` entries, or a node's labels can still delete the Mountpoint Runner Pod on a node at once, which ends every S3 mount on it. See [UPGRADING.md](UPGRADING.md).
- **Kustomize isn't available for v3.** Install with Helm or the EKS add-on.

#### Security and networking

- **The Mountpoint Runner container runs as root.** It has the `SETUID`, `SETGID` and `KILL` capabilities, plus `CHOWN`, `DAC_OVERRIDE` and `FOWNER` when a cache is set, so that it can start each Mountpoint process as its own non-root user. If an admission policy requires non-root containers, add an exception for the `s3-csi-mountpoint-runner` Pods.
- **Mountpoint connects to S3 from the Mountpoint Runner Pods,** labelled `app=s3-csi-mountpoint-runner`, in the driver's namespace, instead of from the node (v1) or from Mountpoint Pods in `mount-s3` (v2). If you limit which Pods can reach the network, with NetworkPolicies or security groups for Pods, allow these Pods to reach S3, and your metrics endpoint if you send Mountpoint metrics. See [METRICS.md](METRICS.md).
- **If you manage the `s3-csi-node` service account yourself** (`node.serviceAccount.create: false`), give it the permissions in the chart's [`templates/serviceaccount-csi-node.yaml`](../charts/aws-mountpoint-s3-csi-driver/templates/serviceaccount-csi-node.yaml). From v2, the new one is `list` on Pods in the driver's namespace, which `s3-csi-node` uses to find the Mountpoint Runner Pod on its node. Without it, new mounts fail.

### If you're upgrading from v2

These apply only if you're upgrading from v2.

- **v2's headroom feature is gone.** If your workloads add v2's headroom scheduling gate, follow [Upgrading workloads that use v2's headroom scheduling gate](#upgrading-workloads-that-use-v2s-headroom-scheduling-gate).
- **Some Helm values are removed.** v3 has no Mountpoint Pods or Headroom Pods, so it ignores `mountpointPod.priorityClassName`, `mountpointPod.preemptingPriorityClassName`, `mountpointPod.headroomPriorityClassName`, `mountpointPod.podLabels`, `experimental.headroomPodImage` and `experimental.headroomPodLabels`, without an error, and no longer installs the `mount-s3-critical` PriorityClass. Keep `mountpointPod.namespace` if you set it: v3 looks there for v2's Mountpoint Pods. For labels on the Mountpoint Runner Pods, use `mountpointRunner.podLabels`.
- **Logs and metrics move to the Mountpoint Runner.** Every volume on a node logs to that node's Mountpoint Runner Pod instead of its own Mountpoint Pod in `mount-s3`, and every line about a volume contains `[<pv-name>]`. Update log queries and dashboards that select `mount-s3` Pods. All volumes on a node send OTLP metrics from the Mountpoint Runner Pod with no label for the volume, so a collector can't tell them apart; add the `log-metrics` mount option to see one volume's metrics. See [LOGGING.md](LOGGING.md) and [METRICS.md](METRICS.md).
- **On OpenShift, files are owned by UID and GID 1000.** v2's Mountpoint Pods ran with a UID that OpenShift assigned from the namespace's range, and the files Mountpoint served showed that UID. v3 starts each Mountpoint with `--uid 1000 --gid 1000` unless the PV sets `uid` and `gid`, or the Pod sets `fsGroup`. Set them in the PV's `mountOptions` if a workload relies on the old owner.
- **New Pods can wait while `s3-csi-node` rolls out.** On a node whose `s3-csi-node` Pod is still v2, new S3 mounts wait until that Pod is replaced, because v3's controller doesn't create the Mountpoint Pods it needs. By default, `node.updateStrategy` replaces the `s3-csi-node` Pods on 10% of nodes at a time. To shorten the wait, raise `node.updateStrategy.rollingUpdate.maxUnavailable` for the upgrade. Keep `type: RollingUpdate`, as described in [Upgrade](#upgrade).

### If you're upgrading from v1

In v1, Mountpoint processes ran on the host, started with `systemd`. In v2 and v3, they run in Pods, so upgrading from v1 also brings these changes:

- **If you never ran v2, set `supportLegacyPodMounts: false`.** By default the chart also installs v2's controller, with cluster-wide permissions, the `MountpointS3PodAttachment` CRD and the `mount-s3` namespace, which v3 uses only to clean up after v2. `supportLegacyPodMounts: false` leaves out the controller and its permissions; the CRD and the namespace are still installed.
- **Mountpoint can't use the node's access to IMDS.** Mountpoint runs in the Mountpoint Runner Pod, not on the host, so it can only reach the [Instance Metadata Service (IMDS)](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-instance-metadata-service.html) if Pods on the node can. [Amazon EKS best practices](https://docs.aws.amazon.com/eks/latest/best-practices/identity-and-access-management.html#_restrict_access_to_the_instance_profile_assigned_to_the_worker_node) recommend blocking Pods' access to IMDS, by requiring IMDSv2 and setting the hop limit to `1`. On such nodes, Mountpoint can't detect the Region by itself, and [driver-level credentials with node IAM profiles](CONFIGURATION.md#driver-level-credentials-with-node-iam-profiles) don't work. To check whether Pods on your nodes can reach IMDS, run a test Pod:

  ```bash
  kubectl run imds-test --restart=Never --rm -it --image=amazonlinux:2 -- bash -c '
    TOKEN=$(curl -s --connect-timeout 3 -X PUT -f -H "X-aws-ec2-metadata-token-ttl-seconds: 60" http://169.254.169.254/latest/api/token)
    if curl -s --connect-timeout 3 -f -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/ >/dev/null || curl -s --connect-timeout 3 -f http://169.254.169.254/latest/meta-data/ >/dev/null; then
      echo "IMDS: accessible"
    else
      echo "IMDS: NOT accessible"
    fi'
  ```

  If it prints `NOT accessible`, before you upgrade:
  - Set `region` in each PV's `mountOptions`. Mountpoint still sets its target throughput from the instance type, which it reads from the instance's DMI tables without IMDS.
  - If the driver uses the node's IAM role for credentials, move it to [EKS Pod Identity](CONFIGURATION.md#driver-level-credentials-with-eks-pod-identity) or [IRSA](CONFIGURATION.md#driver-level-credentials-with-irsa).
- **Mountpoint runs as a non-root user.** The driver sets the permissions on the cache and the mount for you. Only a workload that relies on Mountpoint running as root (`0`) is affected.
- **The driver respects `fsGroup`** in a Pod's `securityContext`. See [Delegating volume permission and ownership change to CSI driver](https://kubernetes.io/docs/tasks/configure-pod-container/security-context/#delegating-volume-permission-and-ownership-change-to-csi-driver).
- **Mountpoint logs go to `kubectl logs`** of the Mountpoint Runner Pod, not to `journalctl` or a `--log-directory`. See [LOGGING.md](LOGGING.md).
- **Files are owned by UID and GID 1000, not root.** v1's Mountpoint ran as root, so the files it served were owned by `0:0` by default. v3 starts each Mountpoint with `--uid 1000 --gid 1000` unless the PV sets `uid` and `gid`, or the Pod sets `fsGroup`.
- **Some v1 Helm values are removed:** `node.mountpointInstallPath`, `initContainer.installMountpoint.resources`, `node.podInfoOnMountCompat.enable` and `experimental.podMounter`. The chart ignores them without an error.
- **The driver tolerates all taints by default.** To keep v1's behaviour, set `node.tolerateAllTaints: false`. See [Configure driver toleration settings](CONFIGURATION.md#configure-driver-toleration-settings).

### Upgrade

Keep `supportLegacyPodMounts` and `supportLegacySystemDMounts` at their default, `true`, so the driver keeps serving the volumes v2 and v1 mounted. If you upgrade from v1 and never ran v2, you can set `supportLegacyPodMounts: false`, so that the chart doesn't install v2's controller and its cluster-wide permissions.

> [!WARNING]
> If you upgrade from v2, we recommend keeping `node.updateStrategy` at its default, `type: RollingUpdate`. If you must use `OnDelete`, you must delete every `s3-csi-node` Pod right after the upgrade, with `kubectl delete pod -n kube-system -l app=s3-csi-node`. Otherwise every node keeps its v2 `s3-csi-node` Pod, and every new mount on it fails, because the v3 controller doesn't create the Mountpoint Pods that the v2 `s3-csi-node` needs. Deleting the `s3-csi-node` Pods doesn't affect running Pods' mounts. New mounts fail for a few seconds while they restart, and kubelet retries them.

Then upgrade with Helm:

```bash
helm repo update
helm upgrade aws-mountpoint-s3-csi-driver aws-mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver \
    --namespace kube-system --values <your-values.yaml>
```

or update the EKS add-on to a v3 version, with your configuration: see [Update an Amazon EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/updating-an-add-on.html) in the Amazon EKS User Guide. Don't use `--reuse-values`; see [Installation and upgrades](#installation-and-upgrades).

Then check that each node runs one `s3-csi-node` Pod and one `s3-csi-mountpoint-runner` Pod:

```bash
kubectl rollout status daemonset s3-csi-node -n kube-system
kubectl get pods -n kube-system -l app=s3-csi-mountpoint-runner -o wide
```

While `s3-csi-node` rolls out, on 10% of nodes at a time by default, rounded up (`node.updateStrategy`), a new Pod that uses an S3 volume on a node that still runs the v2 `s3-csi-node` stays in `ContainerCreating`, with a `FailedMount` event that says `Failed to find corresponding MountpointS3PodAttachment custom resource`, because the v3 controller doesn't create Mountpoint Pods. The Pod mounts at kubelet's next retry after its node's `s3-csi-node` Pod is replaced, within about two minutes. On a large cluster, upgrade when few new Pods start, or shorten the window: set a higher `node.updateStrategy.rollingUpdate.maxUnavailable` for the upgrade, such as `30%`, or delete every `s3-csi-node` Pod once `helm upgrade` returns.

If a Mountpoint Runner Pod doesn't become ready, fix its values and upgrade again, then delete that Pod so that it's recreated with the new values, as the Mountpoint Runner uses the `OnDelete` update strategy.

The Mountpoint Runner DaemonSet is new in v3, so this first upgrade starts every Mountpoint Runner Pod from the new template, and Helm 4's `--wait` or Flux wait for it as usual. Later upgrades and `mountpointRunner` changes don't replace the Mountpoint Runner Pods: if you use Helm 4 or Flux, configure them as in [Upgrading with Helm and GitOps tools](UPGRADING.md#upgrading-with-helm-and-gitops-tools) before then.

### After you upgrade

- **Running Pods keep their v1 or v2 mounts** until they're recreated, and the driver keeps refreshing their credentials. New Pods, and recreated ones, use v3 mounts.
- **The controller cleans up after v2.** Once no Pod uses a v2 Mountpoint Pod, the controller has it unmounted and deletes it, within a few minutes. A finished Pod (Succeeded or Failed), such as a Job's, doesn't count as using it, so you don't need to delete finished Pods by hand.
- **Once no v2 Mountpoint Pods are left,** you can set `supportLegacyPodMounts: false`. The chart then deploys no controller. To check:

  ```bash
  kubectl get pods -n mount-s3
  ```

  Turning it off while v2 Mountpoint Pods are left stops the driver refreshing their credentials, so their volumes lose access to S3 once the credentials expire. It also stops the cleanup: when their workloads stop, the v2 Mountpoint Pods keep running until you delete them.
- **Once no v1 mounts are left,** that is, every Pod that used an S3 volume on v1 has been recreated since, or every node has been replaced, you can set `supportLegacySystemDMounts: false`. Turning it off earlier stops the driver refreshing those mounts' credentials, so they lose access to S3 once the credentials expire.

## Rolling back to v2 or v1

Rolling back to v2 or v1 removes the Mountpoint Runner Pods, which ends the v3 mounts. Pods that have run since before the upgrade keep their v2 Mountpoint Pods or v1 mounts, which don't go through the Mountpoint Runner, so they keep running through the rollback, and v2 or v1 serves them again.

1. **If your PVs cache:** v2 rejects `cache: enabled` and `cache: disabled`, so before you downgrade to v2, recreate every PV that sets either value, and its PVC, while every pod that uses them is stopped. v1 ignores both values, so on v1 such a PV mounts without a cache. To keep a PV caching, give it v2 cache attributes for v2, or the `cache <dir>` mount option for v1, which needs that directory on each node.
2. **Stop the Pods on v3 mounts**, and scale down or delete the workloads they belong to. These commands need `jq`.

   **If you upgraded from v2**, the Pods on v2 mounts are the ones listed in a `MountpointS3PodAttachment`, so this lists every other Pod that uses an S3 volume:

   ```bash
   kubectl get s3pa -o json | jq -r '.items[].spec.mountpointS3PodAttachments[]?[]?.workloadPodUID' > v2-pod-uids.txt
   kubectl get pv -o json | jq -r '.items[] | select(.spec.csi.driver == "s3.csi.aws.com") | .spec.claimRef | select(.) | "\(.namespace)/\(.name)"' > s3-pvcs.txt
   kubectl get pods -A -o json | jq -r --rawfile uids v2-pod-uids.txt --rawfile pvcs s3-pvcs.txt '
     ($uids | split("\n")) as $v2 | ($pvcs | split("\n")) as $s3pvcs | .items[] | .metadata.namespace as $ns
     | select(.metadata.uid as $u | $v2 | index($u) | not)
     | select(any(.spec.volumes[]?; .csi.driver == "s3.csi.aws.com"
         or (.persistentVolumeClaim.claimName as $c | $c != null and ($s3pvcs | index("\($ns)/\($c)")) != null)))
     | "\($ns)/\(.metadata.name)"'
   ```

   **If you upgraded from v1**, nothing in the cluster records which Pods v1 mounted, so this lists the Pods that use an S3 volume and started after the upgrade. Set `UPGRADE_TIME` to when you started the upgrade to v3, in UTC. It misses a Pod that was scheduled before the upgrade but only mounted its volume after it.

   ```bash
   UPGRADE_TIME=2026-01-31T12:00:00Z
   kubectl get pv -o json | jq -r '.items[] | select(.spec.csi.driver == "s3.csi.aws.com") | .spec.claimRef | select(.) | "\(.namespace)/\(.name)"' > s3-pvcs.txt
   kubectl get pods -A -o json | jq -r --arg t "$UPGRADE_TIME" --rawfile pvcs s3-pvcs.txt '
     ($pvcs | split("\n")) as $s3pvcs | .items[] | .metadata.namespace as $ns
     | select((.status.startTime // "") >= $t)
     | select(any(.spec.volumes[]?; .csi.driver == "s3.csi.aws.com"
         or (.persistentVolumeClaim.claimName as $c | $c != null and ($s3pvcs | index("\($ns)/\($c)")) != null)))
     | "\($ns)/\(.metadata.name)"'
   ```
3. **Roll back the driver**, with `helm rollback` to the revision that ran v2 or v1, or by updating the EKS add-on to that version (see [Update an Amazon EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/updating-an-add-on.html)), and wait for the `s3-csi-node` rollout.
4. **Start the stopped workloads again.** On v2, they mount through Mountpoint Pods; on v1, through systemd.

## Upgrading PVs that use the cache

### What changes for a PV that caches

In v2, each mount ran in its own Mountpoint Pod, with [a cache volume the PV described](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2/docs/CACHING.md). In v3, every Mountpoint process on a node runs in one Mountpoint Runner Pod, `s3-csi-mountpoint-runner`, so the node has [one cache volume](CACHING.md#local-data-cache), set in your Helm values or EKS add-on configuration.

PVs now only need to opt in to use the cache volume. See the comparison below for cache `volumeAttributes`:

```yaml
# v2 PV, emptyDir
spec:
  csi:
    volumeAttributes:
      cache: emptyDir
      cacheEmptyDirMedium: ""
      cacheEmptyDirSizeLimit: 1Gi
---
# v2 PV, ephemeral
spec:
  csi:
    volumeAttributes:
      cache: ephemeral
      cacheEphemeralStorageClassName: gp2
      cacheEphemeralStorageResourceRequest: 1Gi
---
# v3 PV
spec:
  csi:
    volumeAttributes:
      cache: enabled
```

v3 treats `cache: emptyDir` and `cache: ephemeral` as `cache: enabled`. The PV caches in its node's cache volume, with the node's type, size and `cache.limitStrategy`, even if the PV asked for another type or StorageClass, such as memory or local NVMe. v3 ignores the attributes `cacheEmptyDirMedium`, `cacheEmptyDirSizeLimit`, `cacheEphemeralStorageClassName` and `cacheEphemeralStorageResourceRequest`, so `cacheEmptyDirSizeLimit` and `cacheEphemeralStorageResourceRequest` no longer cap the cache.

> [!WARNING]
> A PV whose v2 cache used an encrypted StorageClass caches in its node's cache volume on v3, encrypted or not. If any PV's cached data must be encrypted at rest, give an encrypted cache volume to every node where that PV's Pods can run: for example, an `ephemeral` one as [Step 2: Give each node a cache volume](CACHING.md#step-2-give-each-node-a-cache-volume) shows, with `encrypted: "true"` in its EBS StorageClass `parameters`.

v3 also accepts the v1 `cache <dir>` mount option, and ignores its path. Like v2, v3 fails to mount a PV that sets it together with any `cache` volume attribute, even `cache: disabled`.

### Before you upgrade the driver

#### Find the PVs with v1 or v2 cache settings

This command needs `jq`. If it prints nothing, no PV caches, and you can skip the rest of this section.

```bash
kubectl get pv -o json | jq -c '.items[] | select(.spec.csi.driver == "s3.csi.aws.com")
  | {pv: .metadata.name,
     volumeAttributes: (.spec.csi.volumeAttributes // {} | with_entries(select(.key | startswith("cache")))),
     mountOptions: [.spec.mountOptions[]? | select(test("^ *(--)?(cache|max-cache-size)([ =]|$)"))]}
  | select(.volumeAttributes != {} or .mountOptions != [])'
```

A PV's v2 size is its `cacheEmptyDirSizeLimit` or `cacheEphemeralStorageResourceRequest`.

#### Choose a `cache.limitStrategy`

Choose how PVs share the node's cache volume, with Step 1 of [CACHING.md](CACHING.md#step-1-choose-how-pvs-share-the-cache-volume). If PVs on the same node need different cache sizes, which their v2 sizes can show, choose `none` strategy; otherwise we recommend `equalSplit` strategy.

If you choose `none` strategy, add `max-cache-size` (in MiB) to every PV that caches and does not set it yet, and add it to existing PVs before you upgrade to v3. A PV without `max-cache-size` has no cache upper bounds on the v3 driver, and on a node-disk cache can fill the node's disk until the kubelet evicts workload pods. Start from 95% of the PV's v2 size: for `2Gi`, `max-cache-size 1945`. While a PV uses `cache: emptyDir`, keep its `max-cache-size` at or below its `cacheEmptyDirSizeLimit`, or else the v2 driver, from v2.5.0, fails every mount of the PV.

On v2, add the option to live PVs, for example with `kubectl edit pv <name>`: v2 keeps running pods mounted and starts new pods with the new option. v3 also keeps running pods on the PV's old mount options, but on a node where those pods run, a new pod fails to mount until every pod using the PV there has stopped. So after you upgrade to v3, create a new PV instead, as [Using different PV configuration values](CONFIGURATION.md#using-different-pv-configuration-values) shows.

### When you upgrade the driver

[Upgrade the driver to v3](#upgrade) with a cache volume, and the `cache.limitStrategy` you chose, in your Helm values or EKS add-on configuration. On v3, a PV that caches fails to mount on a node without a cache volume. Start from the `mountpointRunner` examples in [CACHING.md](CACHING.md#step-2-give-each-node-a-cache-volume), and size the volume depending on your strategy. The largest v2 size used is a good starting point for the cache volume size. On a node-disk cache, remember to leave room for the v1 or v2 caches of pods that are still running.

Running pods keep their v1 or v2 mount and cache until they are recreated.

### After you upgrade the driver

Keep your existing PVs as they are: they keep working on v3. Write new PVs with `cache: enabled`. To move an existing PV to `cache: enabled`, so it no longer shows a cache type and size that v3 ignores, create a new PV and PVC, without the v1 `cache <dir>` mount option, and move the workload to them, as [Using different PV configuration values](CONFIGURATION.md#using-different-pv-configuration-values) shows. Do this only once you no longer plan to [downgrade to v2](#rolling-back-to-v2-or-v1).

## Upgrading workloads that use v2's headroom scheduling gate

If you used v2's ["Reserving headroom for Mountpoint Pods"](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2/docs/HEADROOM_FOR_MPPOD.md) feature, your workloads add the `s3.csi.aws.com/reserve-headroom-for-mppod` [scheduling gate](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-scheduling-readiness/) to their Pods. v3 needs no headroom, but a Pod with the gate isn't scheduled until something removes it. With `experimental.reserveHeadroomForMountpointPods: true`, the v3 controller does.

1. **Before you upgrade**, keep the gate in your workloads, and keep `experimental.reserveHeadroomForMountpointPods: true` in the Helm values or EKS add-on configuration you upgrade with.
2. **Upgrade.** The v3 controller removes the gate from new Pods. A Pod created while the controller is being replaced waits until the v3 controller is up.
3. **Remove the gate from your workloads**: from your manifests, Helm charts or GitOps repository. This lists the workloads that still add it (it needs `jq`):

   ```bash
   kubectl get deployments,statefulsets,daemonsets,jobs,cronjobs -A -o json | jq -r '.items[]
     | select(any((.spec.template.spec.schedulingGates // .spec.jobTemplate.spec.template.spec.schedulingGates // [])[];
                  .name == "s3.csi.aws.com/reserve-headroom-for-mppod"))
     | "\(.kind)\t\(.metadata.namespace)/\(.metadata.name)"'
   ```

   A Job's Pod template can't change, so let a Job that still adds the gate finish, or recreate it without the gate.
4. **Once that prints nothing**, set `experimental.reserveHeadroomForMountpointPods: false`. This removes the controller's cluster-wide `patch` permission on Pods. Don't roll a Deployment back to a revision that still adds the gate afterwards.

If Pods are stuck in `SchedulingGated` after the upgrade, see [My Pods are stuck in `SchedulingGated` after upgrading from v2](TROUBLESHOOTING.md#my-pods-are-stuck-in-schedulinggated-after-upgrading-from-v2).
