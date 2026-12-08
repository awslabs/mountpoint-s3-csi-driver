# Upgrading Mountpoint for Amazon S3 CSI Driver to v3

In v3, every Mountpoint process on a node runs in one mounter Pod, `s3-csi-mounter`, instead of in a Mountpoint Pod per volume. See [ARCHITECTURE.md](ARCHITECTURE.md). This guide covers:

- [Upgrading from v1 or v2 to v3](#upgrading-from-v1-or-v2-to-v3)
- [Upgrading to a newer v3 release](#upgrading-to-a-newer-v3-release)
- [Rolling back](#rolling-back), to an earlier v3 release or to v2 or v1
- [Upgrading PVs that use the cache](#upgrading-pvs-that-use-the-cache), and [workloads that use v2's headroom scheduling gate](#upgrading-workloads-that-use-v2s-headroom-scheduling-gate)

## Upgrading from v1 or v2 to v3

### Before you upgrade

- **Make room for the mounter.** The mounter Pod reserves its memory and CPU on every node that runs the driver, 4Gi and 500m by default, whether or not any S3 volume is mounted, and each node mounts up to 4 S3 volumes. Size them for your nodes and workloads with [MEMORY.md](MEMORY.md) and [Limit S3 volumes per node](CONFIGURATION.md#limit-s3-volumes-per-node-maxvolumespernode). To give different nodes different settings, see [MIXED_FLEET_CONFIG.md](MIXED_FLEET_CONFIG.md), and make sure no node matches more than one pair, including the default pair.
- **If your PVs cache,** follow [Before you upgrade the driver](#before-you-upgrade-the-driver).
- **If your workloads use v2's headroom scheduling gate,** follow [step 1](#upgrading-workloads-that-use-v2s-headroom-scheduling-gate).
- **If you're upgrading from v1,** read the changes below.

### If you're upgrading from v1

In v1, Mountpoint processes ran on the host, started with `systemd`. In v2 and v3, they run in Pods, so upgrading from v1 also brings these changes:

- **Mountpoint needs IMDS from a Pod.** The mounter doesn't use the node's network, so automatic Region and network bandwidth detection, and [driver-level credentials with node IAM profiles](CONFIGURATION.md#driver-level-credentials-with-node-iam-profiles), need the [IMDS hop limit](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-instance-metadata-options.html) set to `2` or greater. To check, run a test Pod:

  ```bash
  kubectl run imds-test --restart=Never --rm -it --image=amazonlinux:2 -- bash -c '
    TOKEN=$(curl -s --connect-timeout 3 -X PUT -f -H "X-aws-ec2-metadata-token-ttl-seconds: 60" http://169.254.169.254/latest/api/token)
    if curl -s --connect-timeout 3 -f -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/ >/dev/null || curl -s --connect-timeout 3 -f http://169.254.169.254/latest/meta-data/ >/dev/null; then
      echo "IMDS: accessible"
    else
      echo "IMDS: NOT accessible"
    fi'
  ```

  If it's not accessible, raise the hop limit, or set `region` and `maximum-throughput-gbps` in each PV's `mountOptions`.
- **Mountpoint runs as a non-root user.** The driver sets the permissions on the cache and the mount for you. Only a workload that relies on Mountpoint running as root (`0`) is affected.
- **The driver respects `fsGroup`** in a Pod's `securityContext`. See [Delegating volume permission and ownership change to CSI driver](https://kubernetes.io/docs/tasks/configure-pod-container/security-context/#delegating-volume-permission-and-ownership-change-to-csi-driver).
- **Mountpoint logs go to `kubectl logs`** of the mounter Pod, not to `journalctl` or a `--log-directory`. See [LOGGING.md](LOGGING.md).
- **The driver tolerates all taints by default.** To keep v1's behaviour, set `node.tolerateAllTaints: false`. See [Configure driver toleration settings](CONFIGURATION.md#configure-driver-toleration-settings).

### Upgrade

Keep `supportLegacyPodMounts` and `supportLegacySystemDMounts` at their default, `true`, so the driver keeps serving the volumes v2 and v1 mounted. Then upgrade with Helm:

```bash
helm repo update
helm upgrade aws-mountpoint-s3-csi-driver aws-mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver \
    --namespace kube-system --values <your-values.yaml>
```

or update the EKS add-on to a v3 version, with your configuration. Don't use `--reuse-values`: it renders the v3 chart on v2's values, which miss v3 values such as `mounter.maxVolumesPerNode`.

Then check that each node runs one `s3-csi-node` Pod and one `s3-csi-mounter` Pod:

```bash
kubectl rollout status daemonset s3-csi-node -n kube-system
kubectl get pods -n kube-system -l app=s3-csi-mounter -o wide
```

If a mounter Pod doesn't become ready, fix its values and upgrade again, then delete that Pod so that it's recreated with the new values, as the mounter uses the `OnDelete` update strategy.

### After you upgrade

- **Running Pods keep their v1 or v2 mounts** until they're recreated, and the driver keeps refreshing their credentials. New Pods, and recreated ones, use v3 mounts.
- **The controller cleans up after v2.** Once no Pod uses a v2 Mountpoint Pod, the controller has it unmounted and deletes it, within a few minutes.
- **Once no v2 Mountpoint Pods are left,** you can set `supportLegacyPodMounts: false`. The chart then deploys no controller. To check:

  ```bash
  kubectl get pods -n mount-s3
  ```

  Turning it off while v2 Mountpoint Pods are left stops the credential refresh and unmounting of their volumes.
- **Once no v1 mounts are left,** that is, every Pod that used an S3 volume on v1 has been recreated since, or every node has been replaced, you can set `supportLegacySystemDMounts: false`. Turning it off earlier means the driver no longer recognises those mounts, so it can't unmount them.

## Upgrading to a newer v3 release

Upgrade with Helm or the EKS add-on as usual. The upgrade replaces `s3-csi-node` on every node, which doesn't affect active mounts. Each node's mounter keeps running the previous version, because the mounter uses the `OnDelete` update strategy, and replacing it ends every mount on its node. Until it's replaced, the node's `s3-csi-node` logs a warning:

```
image mismatch on node <node>: s3-csi-node runs "<new image>", s3-csi-mounter runs "<old image>". Mounts are still served. ...
```

With Helm 4, use `--wait=legacy` or no `--wait`. Helm 4's `--wait` uses the `watcher` strategy, which waits for every DaemonSet to roll out. An `OnDelete` DaemonSet doesn't roll out by itself, so the upgrade times out and fails.

To move a node's mounter to the new version, recycle the node, for example with an EKS node group update or Karpenter drift. If that's not feasible, replace the mounter in place:

```bash
kubectl cordon <node-name>
kubectl drain <node-name> --ignore-daemonsets
kubectl delete pod -n kube-system -l app=s3-csi-mounter --field-selector spec.nodeName=<node-name>
kubectl uncordon <node-name>
```

Don't delete a mounter Pod without draining its node first: it breaks every S3 mount on the node. Changed `mounter` values, such as its memory request or `maxVolumesPerNode`, also reach a node only when its mounter is replaced.

## Rolling back

### To an earlier v3 release

Roll back with Helm, or update the EKS add-on to the earlier version:

```bash
helm history aws-mountpoint-s3-csi-driver -n kube-system
helm rollback aws-mountpoint-s3-csi-driver <revision> -n kube-system
```

As with an upgrade, `s3-csi-node` is replaced, and each mounter keeps its version until it's replaced, so mounts keep working. Replace the mounters as described in [Upgrading to a newer v3 release](#upgrading-to-a-newer-v3-release).

### To v2 or v1

Rolling back to v2 or v1 removes the mounter Pods, which ends the v3 mounts. Pods that have run since before the upgrade keep their v2 Mountpoint Pods or v1 mounts, which don't go through the mounter, so they keep running through the rollback, and v2 or v1 serves them again.

1. **If your PVs cache:** v2 rejects `cache: enabled` and `cache: disabled`, so before you downgrade to v2, recreate every PV that sets either value, and its PVC, while every pod that uses them is stopped. v1 ignores both values, so on v1 such a PV mounts without a cache. To keep a PV caching, give it v2 cache attributes for v2, or the `cache <dir>` mount option for v1, which needs that directory on each node.
2. **Stop the Pods on v3 mounts**: those that started using an S3 volume after the upgrade. To list them (it needs `jq`), set `UPGRADE_TIME` to when you started the upgrade to v3, in UTC:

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

   Scale down or delete the workloads they belong to.
3. **Roll back the driver**, for example with `helm rollback` to the revision that ran v2 or v1, and wait for the `s3-csi-node` rollout.
4. **Start the stopped workloads again.** On v2, they mount through Mountpoint Pods; on v1, through systemd.

## Upgrading PVs that use the cache

### What changes for a PV that caches

In v2, each mount ran in its own Mountpoint Pod, with a cache volume the PV described. In v3, every Mountpoint process on a node runs in one mounter Pod, `s3-csi-mounter`, so the node has [one cache volume](CACHING.md#local-data-cache), set in your Helm values or EKS add-on configuration.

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

v3 treats `cache: emptyDir` and `cache: ephemeral` as `cache: enabled`. The PV caches in its node's cache volume, with the node's type, size and `cache.limitStrategy`, even if the PV asked for another type or StorageClass, such as memory, local NVMe or an encrypted EBS class. v3 ignores the four `cacheEmptyDir*` and `cacheEphemeral*` attributes, so `cacheEmptyDirSizeLimit` and `cacheEphemeralStorageResourceRequest` no longer cap the cache.

v3 also accepts the v1 `cache <dir>` mount option, and ignores its path.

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

If you choose `none` strategy, add `max-cache-size` (in MiB) to every PV that caches and does not set it yet. A PV without it has no cache upper bounds on the v3 driver, and on a node-disk cache can fill the node's disk until the kubelet evicts workload pods. Start from 95% of the PV's v2 size: for `2Gi`, `max-cache-size 1945`. While a PV uses `cache: emptyDir`, keep its `max-cache-size` at or below its `cacheEmptyDirSizeLimit`, or else v2 driver would fail every mount of the PV.

You can add the option to a live PV on v2, for example with `kubectl edit pv <name>`.

### When you upgrade the driver

Upgrade the driver to v3 with a cache volume, and the `cache.limitStrategy` you chose, in your Helm values or EKS add-on configuration. On v3, a PV that caches fails to mount on a node without a cache volume. Start from the `mounter` examples in [CACHING.md](CACHING.md#step-2-give-each-node-a-cache-volume), and size the volume depending on your strategy. The largest v2 size used is a good starting point for the cache volume size. On a node-disk cache, remember to leave room for the v1 or v2 caches of pods that are still running.

Running pods keep their v1 or v2 mount and cache until they are recreated.

### After you upgrade the driver

Once you no longer plan to downgrade to v2, we recommend switching each PV to `cache: enabled`, so the PV no longer shows a cache type and size that v3 ignores. Kubernetes does not allow editing a PV's `volumeAttributes`, so switching a PV means stopping every pod that uses the PV, and recreating it and its PVC with `cache: enabled` in place of its v1 or v2 cache settings.

<!-- TODO: link to the guide on changing a PV's volumeAttributes, with the steps (recreate in place, or move the workload to a new PV and PVC), once it exists. -->

## Upgrading workloads that use v2's headroom scheduling gate

If you used v2's "Reserving headroom for Mountpoint Pods" feature, your workloads add the `s3.csi.aws.com/reserve-headroom-for-mppod` [scheduling gate](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-scheduling-readiness/) to their Pods. v3 needs no headroom, but a Pod with the gate isn't scheduled until something removes it. With `experimental.reserveHeadroomForMountpointPods: true`, the v3 controller does.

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
