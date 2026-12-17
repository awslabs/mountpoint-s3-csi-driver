# Upgrading, rolling back and changing the configuration of Mountpoint for Amazon S3 CSI Driver v3

This guide covers changes to a cluster that already runs v3: upgrading to a newer v3 release, rolling back to an earlier one, and changing the configuration. To upgrade from v1 or v2, or to roll back to them, see [UPGRADING_TO_V3.md](UPGRADING_TO_V3.md).

## How a change reaches the nodes

The driver runs two DaemonSets on each node, `s3-csi-node` and `s3-csi-mounter`, and they take changes differently. See [ARCHITECTURE.md](ARCHITECTURE.md).

**A release upgrade or rollback** changes the image of both:

- **`s3-csi-node`** is replaced on every node when you apply it, one node at a time. Mounts aren't affected. New mounts on a node fail for a few seconds while its `s3-csi-node` restarts, and kubelet retries them.
- **The mounter** keeps running its current release until its Pod is replaced, because it uses the `OnDelete` update strategy: replacing it ends every S3 mount on its node. See [Replacing a node's mounter](#replacing-a-nodes-mounter).

**A configuration change**, to your Helm values or EKS add-on configuration, depends on which value you change:

| Values | When the change reaches a node |
|---|---|
| `node` values, such as `node.logLevel` or `node.serviceAccount` | When you apply it, as `s3-csi-node` restarts on each node. Mounts aren't affected. |
| `mounter` values, such as `mounter.resources`, `mounter.maxVolumesPerNode`, `mounter.cache` or `mounter.logLevel` | Only when the node's mounter Pod is replaced. See [Replacing a node's mounter](#replacing-a-nodes-mounter). |
| Tolerations: `node.tolerateAllTaints`, `node.defaultTolerations` and `node.tolerations`, which both `s3-csi-node` and the mounter use | Right away, without waiting for the mounter to be replaced: `s3-csi-node` restarts on every node with the new tolerations. On a node with a taint the new tolerations don't allow, `s3-csi-node` is removed and not recreated, so new mounts there fail and credentials stop being refreshed. For a `NoExecute` taint, Kubernetes also deletes the node's mounter Pod right away, even with `OnDelete`, which ends every S3 mount there. For a `NoSchedule` taint, the mounter keeps running, but isn't recreated once it's deleted. Cordon and drain those nodes first. |
| Placement: adding, removing or renaming an `additionalDaemonSets` entry, or changing a pair's `nodeSelector` or `affinity`. Changing a node's labels has the same effect. | Right away. Kubernetes deletes the mounter Pod on each node a pair stops matching, even with `OnDelete`, which ends every S3 mount there. Cordon and drain those nodes first. See [MIXED_FLEET_CONFIG.md](MIXED_FLEET_CONFIG.md#updating-the-configuration). |

A node's volume limit comes from its running mounter Pod, so a new `mounter.maxVolumesPerNode` reaches the scheduler when the mounter is replaced: within about 10 seconds on Kubernetes 1.35 and later and EKS 1.34 and later, and on earlier versions when the node's `s3-csi-node` restarts.

## Upgrading to a newer v3 release

1. **Upgrade** with Helm, with your values, or update the EKS add-on to the new version (see [Update an Amazon EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/updating-an-add-on.html) in the Amazon EKS User Guide):

   ```bash
   helm repo update
   helm upgrade aws-mountpoint-s3-csi-driver aws-mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver \
       --namespace kube-system --values <your-values.yaml>
   ```

   If you use Helm 4's `--wait` or `--rollback-on-failure`, or deploy with Flux, see [Upgrading with Helm and GitOps tools](#upgrading-with-helm-and-gitops-tools) first.
2. **Wait for `s3-csi-node`** to roll out:

   ```bash
   kubectl rollout status daemonset s3-csi-node -n kube-system
   ```

   Each mounter keeps running the previous release, and serving its mounts. Until it's replaced, the node's `s3-csi-node` logs a warning:

   ```
   image mismatch on node <node>: s3-csi-node runs "<new image>", s3-csi-mounter runs "<old image>". Mounts are still served. ...
   ```
3. **Replace the mounters,** node by node, as described in [Replacing a node's mounter](#replacing-a-nodes-mounter). You can do it later, for example at your next node rotation.

## Rolling back to an earlier v3 release

Roll back with Helm, or update the EKS add-on to the earlier version (see [Update an Amazon EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/updating-an-add-on.html)):

```bash
helm history aws-mountpoint-s3-csi-driver -n kube-system
helm rollback aws-mountpoint-s3-csi-driver <revision> -n kube-system
```

As with an upgrade, `s3-csi-node` rolls back on every node, and each mounter keeps the version it runs, so mounts keep working. Then [replace the mounters](#replacing-a-nodes-mounter).

## Changing the configuration

1. **Apply the change** with `helm upgrade` and your full values file, or by updating the EKS add-on configuration (see [Update an Amazon EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/updating-an-add-on.html)). Don't use `--reuse-values` together with an `additionalDaemonSets` entry set to `null`, since it keeps the entry: see [MIXED_FLEET_CONFIG.md](MIXED_FLEET_CONFIG.md#updating-the-configuration). A change to a `mounter` value leaves the mounter DaemonSet not rolled out, so the same settings as for an upgrade apply: see [Upgrading with Helm and GitOps tools](#upgrading-with-helm-and-gitops-tools).
2. **If the change moves a pair to other nodes, or no longer tolerates a taint some nodes have,** cordon and drain those nodes before you apply it, then uncordon them.
3. **If the change is a `mounter` value,** [replace the mounters](#replacing-a-nodes-mounter) on the nodes it applies to. Until then, they keep the old settings.

## Upgrading with Helm and GitOps tools

An upgrade, or a change to a `mounter` value, changes the mounter DaemonSet's Pod template, but its Pods keep running until you [replace them](#replacing-a-nodes-mounter), because it uses the `OnDelete` update strategy. Tools that wait for every Pod to run the new template treat the mounter DaemonSet as still in progress, so they wait until their timeout and then report the upgrade as failed, even though it was applied and mounts keep working. Configure them as follows:

| Tool | What to use |
|---|---|
| Helm 3 | Works with or without `--wait` and `--atomic`. Helm 3 doesn't wait for an `OnDelete` DaemonSet's Pods. |
| Helm 4 | Use `--wait=legacy`, or neither `--wait` nor `--rollback-on-failure`. Helm 4's `--wait` (the `watcher` strategy) times out and marks the release as failed. `--rollback-on-failure` waits the same way, and on the timeout rolls the release back, reverting the upgrade. To use it, add `--wait=legacy`. |
| Flux `HelmRelease` | Use a `HelmRepository` source for `https://awslabs.github.io/mountpoint-s3-csi-driver` and set `spec.upgrade.disableWait: true`, as in the example below. Without it, the release becomes `UpgradeFailed` once `spec.timeout` passes, and stays `UpgradeFailed` even after you replace the mounters, until the next upgrade. |
| Flux `Kustomization` that applies the chart's rendered manifests (from `helm template`) | Don't set `wait: true`, and leave the mounter DaemonSets out of `healthChecks`. Otherwise every reconciliation fails its health check (`HealthCheckFailed`) and the `Kustomization` stays `Progressing`, until you replace the mounters. A `Kustomization` that applies a `HelmRelease` follows the `HelmRelease` row instead. |
| Argo CD | No change needed. Argo CD reports an `OnDelete` DaemonSet as `Healthy` once its template is applied. |

A minimal Flux example:
```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: HelmRepository
metadata:
  name: aws-mountpoint-s3-csi-driver
  namespace: kube-system
spec:
  url: https://awslabs.github.io/mountpoint-s3-csi-driver
  interval: 1h
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: aws-mountpoint-s3-csi-driver
  namespace: kube-system
spec:
  interval: 10m
  chart:
    spec:
      chart: aws-mountpoint-s3-csi-driver
      version: "<version>"
      sourceRef:
        kind: HelmRepository
        name: aws-mountpoint-s3-csi-driver
  upgrade:
    disableWait: true
  values: {}  # your values
```

With the waiting tools, the upgrade only completes if every mounter Pod is replaced before the timeout, by any of the ways in [Replacing a node's mounter](#replacing-a-nodes-mounter). A longer timeout doesn't help on its own, since the Pods are never replaced without you.

## Replacing a node's mounter

The simplest way is to recycle the node, for example with an EKS managed node group update or Karpenter drift: the new node starts with the current mounter.

If recycling isn't feasible, replace the mounter in place:

```bash
NODE=<node-name>
kubectl cordon "$NODE" && \
  kubectl drain "$NODE" --ignore-daemonsets && \
  kubectl delete pod -n kube-system -l app=s3-csi-mounter --field-selector spec.nodeName="$NODE" && \
  kubectl wait --for=condition=Ready pod -n kube-system -l app=s3-csi-mounter --field-selector spec.nodeName="$NODE" --timeout=5m && \
  kubectl uncordon "$NODE"
```

Each command runs only if the one before it succeeded, so the mounter Pod is only deleted once `kubectl drain` has succeeded. Deleting it while Pods with S3 volumes still run on the node breaks their mounts: they get `Transport endpoint is not connected` errors, and a `FailedMount` event saying to recreate them. Recreating the Pods mounts their volumes again. If `kubectl wait` reports `no matching resources found`, the new mounter Pod wasn't created yet: run the last two commands again.

`kubectl drain --ignore-daemonsets` leaves DaemonSet Pods on the node, including your own DaemonSets that use S3 volumes, so their mounts break when the mounter is replaced. Once the new mounter is `Ready`, delete those Pods on the node, and their DaemonSet recreates them with working mounts. To list the Pods still on the node:

```bash
kubectl get pods --all-namespaces --field-selector spec.nodeName="$NODE"
```

If `kubectl drain` fails:

- **"cannot delete Pods with local storage"**: add `--delete-emptydir-data`.
- **"cannot delete Pods that declare no controller"** or **"cannot delete Pods with local storage"** for `mount-s3/mp-*` Pods: these are v2 Mountpoint Pods left after an upgrade from v2. Add `--force --delete-emptydir-data` (see [TROUBLESHOOTING.md](TROUBLESHOOTING.md#my-node-drain-fails-with-cannot-delete-pods-that-declare-no-controller)). `--force` also deletes any of your own Pods that no controller manages.
- **It times out waiting for `mount-s3/mp-*` Pods:** v2 Mountpoint Pods keep their mount for up to 10 minutes after they're asked to stop, so their workloads can shut down. Give `kubectl drain` a `--timeout` longer than that, or replace the mounter once your own Pods have left the node: v2 mounts don't go through the mounter.
