# Upgrading Mountpoint for Amazon S3 CSI Driver to v3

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

### Upgrade the driver

Upgrade the driver to v3 with a cache volume, and the `cache.limitStrategy` you chose, in your Helm values or EKS add-on configuration. On v3, a PV that caches fails to mount on a node without a cache volume. Start from the `mounter` examples in [CACHING.md](CACHING.md#step-2-give-each-node-a-cache-volume), and size the volume depending on your strategy. The largest v2 size used is a good starting point for the cache volume size. On a node-disk cache, remember to leave room for the v1 or v2 caches of pods that are still running.

Running pods keep their v1 or v2 mount and cache until they are recreated.

<!-- TODO: link to the general v3 upgrade steps once they exist: check that no node matches more than one `additionalDaemonSets` pair, including the default pair; check that each mounter DaemonSet is ready (if one is not, fix its values, upgrade again, and delete its Pods that are not ready, since it uses OnDelete); then wait for the s3-csi-node rollout. -->

### After you upgrade the driver

Once you no longer plan to downgrade to v2, we recommend switching each PV to `cache: enabled`, so the PV no longer shows a cache type and size that v3 ignores. Kubernetes does not allow editing a PV's `volumeAttributes`, so switching a PV means stopping every pod that uses the PV, and recreating it and its PVC with `cache: enabled` in place of its v1 or v2 cache settings.

<!-- TODO: link to the guide on changing a PV's volumeAttributes, with the steps (recreate in place, or move the workload to a new PV and PVC), once it exists. -->

### Downgrading to v2 or v1

v2 rejects `cache: enabled` and `cache: disabled`, so before you downgrade to v2, recreate every PV that sets either value, and its PVC, while every pod that uses them is stopped. v1 ignores both values, so on v1 such a PV mounts without a cache. To keep a PV caching, give it v2 cache attributes for v2, or the `cache <dir>` mount option for v1, which needs that directory on each node.

<!-- TODO: link to the general v3 downgrade steps once they exist: stop every workload that uses an S3 volume, since the downgrade removes the mounter Pods that serve every v3 mount; downgrade the driver and wait for the s3-csi-node rollout; then start the workloads again. -->

## Upgrading workloads that use v2's headroom scheduling gate

### What changes

v2's "Reserving headroom for Mountpoint Pods" feature had you add the `s3.csi.aws.com/reserve-headroom-for-mppod` [scheduling gate](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-scheduling-readiness/) to your workload Pods, usually in the Pod template of a Deployment, StatefulSet or Job. While a Pod has a scheduling gate, Kubernetes doesn't schedule it. The v2 controller removed the gate once it had made room for the Pod's Mountpoint Pods.

v3 runs every Mountpoint process on a node in the one mounter Pod, so it needs no headroom, and by default nothing removes the gate. A Pod created with it after the upgrade stays in `SchedulingGated` and never starts. So remove the gate from your workloads before you upgrade.

The commands below need `jq`.

### Before you upgrade the driver

#### Find the workloads that add the gate

This lists every Deployment, StatefulSet, DaemonSet, ReplicaSet, Job and CronJob whose Pod template adds the gate. If it prints nothing and you don't create gated Pods any other way (see below), you can skip the rest of this section.

```bash
kubectl get deployments,statefulsets,daemonsets,replicasets,jobs,cronjobs -A -o json | jq -r '.items[]
  | select(any((.spec.template.spec.schedulingGates // .spec.jobTemplate.spec.template.spec.schedulingGates // [])[];
               .name == "s3.csi.aws.com/reserve-headroom-for-mppod"))
  | "\(.kind)\t\(.metadata.namespace)/\(.metadata.name)"'
```

For example:

```
Deployment	team-a/web
ReplicaSet	team-a/web-5dd7b6444
StatefulSet	team-a/db
Job	team-a/batch
CronJob	team-a/nightly
```

Check Pods you create in other ways too, since this command can't see them: manifests you apply yourself, operators, and other controllers.

Don't look for the gate on running Pods: v2 removed it from each Pod once it was scheduled, so a running Pod no longer shows it even if its template still adds it.

#### Remove the gate from them

Remove the gate wherever the workload is defined: in your manifests, Helm charts or Git repository. If a GitOps tool such as Argo CD or Flux applies your manifests, change them in the repository it syncs from, or it puts the gate back.

To remove it from a Deployment, StatefulSet or DaemonSet in the cluster directly, use the kind and name that the command above printed, for example `deployment web` or `statefulset db`:

```bash
kubectl get <kind> <name> -n <namespace> -o json \
  | jq --arg gate "s3.csi.aws.com/reserve-headroom-for-mppod" \
      '.spec.template.spec.schedulingGates |= map(select(.name != $gate))' \
  | kubectl replace -f -
```

A Deployment then rolls out Pods without the gate. For a CronJob, the gate is one level deeper:

```bash
kubectl get cronjob <name> -n <namespace> -o json \
  | jq --arg gate "s3.csi.aws.com/reserve-headroom-for-mppod" \
      '.spec.jobTemplate.spec.template.spec.schedulingGates |= map(select(.name != $gate))' \
  | kubectl replace -f -
```

Some workloads keep the gate even after this:

* **Jobs.** Kubernetes doesn't allow changing a Job's Pod template, and the command above fails with `spec.template: Invalid value`. A Job that already exists, including one a CronJob created before you changed the CronJob, keeps creating Pods with the gate, for example when it retries. Let such Jobs finish before you upgrade, or recreate them without the gate.
* **ReplicaSets of earlier Deployment revisions.** They keep the gate, so `kubectl rollout undo` to one of those revisions brings it back. ReplicaSets your Deployments own show up in the list above; you don't need to change them, as long as you don't roll back to them.

If you can't remove the gate from every workload before you upgrade, set `experimental.reserveHeadroomForMountpointPods` to `true` in your Helm values or EKS add-on configuration. The v3 controller then removes the gate from any Pod that carries it. If you used the feature on v2 and upgrade with your v2 values, for example with `helm upgrade --reuse-values`, it's already set. With it on, the controller has cluster-wide `patch` permission on Pods, so turn it off once no workload adds the gate.

### After you upgrade the driver

#### Check for Pods stuck on the gate

```bash
kubectl get pods -A -o json | jq -r '.items[]
  | select(any(.spec.schedulingGates[]?; .name == "s3.csi.aws.com/reserve-headroom-for-mppod"))
  | "\(.metadata.namespace)/\(.metadata.name)"'
```

This prints nothing if no Pod is stuck.

#### Free them

How you free them depends on `experimental.reserveHeadroomForMountpointPods`:

* **If you set it to `true`**, the v3 controller removes the gate from these Pods within seconds, and you can skip this step. If they still stay gated, see [My Pods are stuck in `SchedulingGated` after upgrading from v2](TROUBLESHOOTING.md#my-pods-are-stuck-in-schedulinggated-after-upgrading-from-v2).
* **If you left it at `false`** (the default), nothing in v3 removes the gate, so remove it yourself. Pods can be stuck even if you removed the gate from every workload before upgrading: for example a Pod that was still waiting on the gate when you upgraded, a Pod an existing Job created, or a StatefulSet's Pod that never started.

This removes the gate from every Pod that carries it, and leaves a Pod's other scheduling gates alone. The Pods are then scheduled as usual:

```bash
kubectl get pods -A -o json | jq -r --arg gate "s3.csi.aws.com/reserve-headroom-for-mppod" '.items[]
  | . as $pod | ($pod.spec.schedulingGates // []) | to_entries[] | select(.value.name == $gate)
  | "\($pod.metadata.namespace) \($pod.metadata.name) \(.key)"' \
| while read -r ns name index; do
    kubectl patch pod "$name" -n "$ns" --type=json \
      -p "[{\"op\":\"remove\",\"path\":\"/spec/schedulingGates/$index\"}]"
  done
```

Do this even for workloads whose template you have already fixed: a StatefulSet doesn't replace a Pod that never started, so its stuck Pod stays gated until you free it or delete it. For a Deployment's Pod, deleting the Pod also works, since the Deployment recreates it from the fixed template.

Then make sure the workloads don't add the gate any more, as described in [Before you upgrade the driver](#before-you-upgrade-the-driver-1), or new Pods get stuck again. Once none does, set `experimental.reserveHeadroomForMountpointPods` back to `false` if you turned it on.
