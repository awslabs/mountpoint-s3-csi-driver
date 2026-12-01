# Troubleshooting

If the CSI Driver is not working as expected, there are some common errors to look out for and this document lists these common errors. If you still experience problems, feel free to [create a GitHub issue](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/new/choose) with all the details.

Regardless of the issue, a good first step would be checking logs from the CSI Driver and Mountpoint by following the [logging guide](./LOGGING.md). Also, [troubleshooting guide of Mountpoint](https://github.com/awslabs/mountpoint-s3/blob/main/doc/TROUBLESHOOTING.md) might be useful as well.

## I'm trying to use multiple S3 volumes in the same Pod but my Pod is stuck at `ContainerCreating` status

Make sure to use unique `volumeHandle` in your `PersistentVolume`s. For example, if you use the following:

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: s3-pv-1
spec:
  # ...
  csi:
    driver: s3.csi.aws.com
    volumeHandle: s3-csi-driver-volume # <-- Must be unique
    # ...
---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: s3-pv-2
spec:
  # ...
  csi:
    driver: s3.csi.aws.com
    volumeHandle: s3-csi-driver-volume # <-- Must be unique
    # ...
```

Kubernetes will only process the mount procedure for one of the volumes, and the other volume will be stuck pending and therefore the Pod will be stuck at `ContainerCreating` status. You need to make sure `volumeHandle` is unique in each volume. See [multiple_buckets_one_pod.yaml](../examples/kubernetes/static_provisioning/multiple_buckets_one_pod.yaml) example for a correct usage.

When encountering this issue, you may see errors similar to the one below in `kubelet` logs:

```
E1118 09:00:04.929385    4821 pod_workers.go:1301] "Error syncing pod, skipping" err="unmounted volumes=[s3-volume-02], unattached volumes=[], failed to process volumes=[s3-volume-02]: context deadline exceeded" pod="my-namespace/my-pod" podUID="c0f72deb-0acf-401f-9f29-43ec0bb9db06"
```

## I'm using `subPath` of a S3 volume and getting `No such file or directory` errors

_This issue can also be observed as Pod getting stuck at `Terminating`/`Error` status._

This can happen due to behaviour of Mountpoint that if you delete all the files in a `subPath` mount, the directory will disappear after the last file has been deleted. After that point, the `subPath` mount will become unusable, for example, given the following Pod:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: busybox
spec:
  containers:
    - name: busybox
      # ...
      volumeMounts:
        - mountPath: "/data"
          subPath: some-prefix
          name: vol
```

If you perform the following steps to delete all files in `/data`:

```bash
$ kubectl exec -it busybox -- /bin/sh
# ls data/
# echo hello > /data/hello.txt
# rm /data/hello.txt
# ls /data
ls: /data: No such file or directory
```

The `/data` will become unusable and if you try to remove this Pod it will get stuck at `Terminating`/`Error` status.

There are some possible workarounds:
- You can use `prefix` feature of Mountpoint to mount a sub path:
  ```yaml
  apiVersion: v1
  kind: PersistentVolume
  metadata:
    name: s3-pv
  spec:
    # ...
    mountOptions:
      # ...
      - prefix some-prefix/ # <-

  ```

- You can keep the `subPath` mount alive by creating a marker file, e.g. `echo keep-prefix > /data/.keep-prefix`.

There is also [a feature request on Mountpoint](https://github.com/awslabs/mountpoint-s3/issues/1055) to improve this behaviour, and if the provided workarounds wouldn't work for you, we'd recommend adding +1 (via 👍 emoji on the original post) to help us to track interest on this feature.

## My Pods using `subPath` fail with `CreateContainerConfigError` and "failed to create subPath directory"

_This issue only affects Kubernetes versions before v1.37.0._

When multiple Pods that [share a single Mountpoint instance](./MOUNTPOINT_POD_SHARING.md) use the same `subPath`, are started on the same node at the same time, and the `subPath` directory doesn't exist yet, some of the containers may fail to start. The container's status shows `CreateContainerConfigError`, and the Pod has an event like:

```
Warning  Failed  ...  kubelet  Error: failed to create subPath directory for volumeMount "data" of container "app"
```

On Kubernetes v1.31 to v1.35, the kubelet logs on the node also show the underlying `file exists` error (on v1.36, this log line doesn't include the error):

```
"Failed to create subPath directory for volumeMount of the container" err="cannot create directory /var/lib/kubelet/pods/<pod-uid>/volumes/kubernetes.io~csi/<pv-name>/mount/<sub-path>: file exists" containerName="app" volumeMountName="data"
```

This is caused by a [kubelet race condition](https://github.com/kubernetes/kubernetes/issues/94198) during concurrent `subPath` directory creation: kubelet checks whether the directory exists, and then fails if another Pod created it in the meantime. It is more likely with the CSI Driver v2, because Pods that share a Mountpoint instance see each other's directories. The race is [fixed](https://github.com/kubernetes/kubernetes/pull/134540) in Kubernetes v1.37.0.

The failure is usually transient: kubelet retries starting the container, and by then the directory usually exists, so kubelet doesn't try to create it. However, Pod startup is delayed until the retry succeeds.

There are some possible workarounds:
- Upgrade your cluster to Kubernetes v1.37.0 or later.
- Make sure the `subPath` directory exists before the Pods start, for example by uploading a marker object such as `some-prefix/.keep` to your bucket. Mountpoint [infers directories from the `/` separator in your object keys](https://github.com/awslabs/mountpoint-s3/blob/main/doc/SEMANTICS.md#directories), and kubelet only creates the `subPath` directory if it doesn't exist.
- Use the `prefix` mount option of Mountpoint instead of Kubernetes `subPath`. With this option, [only objects in your bucket that begin with the given prefix will be visible with Mountpoint](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#mounting-a-bucket-prefix), so kubelet doesn't need to create a directory. The prefix must end with `/`, and you need a separate PersistentVolume, with a unique `volumeHandle`, for each prefix. Pods using different PersistentVolumes don't share a Mountpoint instance, so this can increase the number of Mountpoint Pods on your nodes:
  ```yaml
  apiVersion: v1
  kind: PersistentVolume
  metadata:
    name: s3-pv
  spec:
    # ...
    mountOptions:
      # ...
      - prefix some-prefix/ # <-
  ```
  Then remove `subPath` from the `volumeMounts` of your Pods.

## I'm using an S3 Outposts bucket and am getting 'The bucket does not exist' errors

When using S3 Outposts, it is required to include the full ARN for your Outpost bucket in the `bucketName` field.
See [the S3 Outposts example](../examples/kubernetes/static_provisioning/outpost_bucket.yaml).

## I'm using experimental "Reserving headroom for Mountpoint Pods" feature and my pods are stuck in `SchedulingGated`

> [!NOTE]
> V3 has no Headroom Pods, so it doesn't use the `s3.csi.aws.com/reserve-headroom-for-mppod` scheduling gate. While `supportLegacyPodMounts` is `true` (the default), the controller removes the gate from any Pod that still carries it. If you set `supportLegacyPodMounts` to `false`, remove the gate from your Pod specs first, or those Pods stay in `SchedulingGated`.

The [Reserving headroom for Mountpoint Pods](./HEADROOM_FOR_MPPOD.md) requires you to add [Pod Scheduling Gates](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-scheduling-readiness/) to your Workload Pods to opt-in. The CSI Driver then creates necessary Headroom Pods and removes the scheduling gate - making it ready to be scheduled.

If your Workload Pods are stuck in `SchedulingGated`, that means the CSI Driver fails to create Headroom Pods or remove the scheduling gate. In this case you can check the CSI Driver's controller logs to see if it experiences any errors:

```bash
$ kubectl logs -n kube-system -l app=s3-csi-controller
```

See [logging guide](./LOGGING.md#the-controller-component-aws-s3-csi-controller) for more details.

Another thing to ensure is that you're using correct scheduling gate, the CSI Driver expects the scheduling gate to be `s3.csi.aws.com/reserve-headroom-for-mppod`, and would ignore any other scheduling gates. See [configuration guide of Reserving headroom for Mountpoint Pods](./HEADROOM_FOR_MPPOD.md#how-is-it-used) feature for more details.

## My Pod is stuck at `ContainerCreating` with error "driver name s3.csi.aws.com not found in the list of registered CSI drivers"

This error can occur due to a race condition during node startup where workload pods are scheduled before the S3 CSI driver has completed registration with kubelet.

The S3 CSI driver includes a feature to prevent this race condition by using node startup taints. When a node is tainted with `s3.csi.aws.com/agent-not-ready:NoExecute`, workload pods cannot be scheduled on that node until the S3 CSI driver removes the taint after successful startup. See the [configuration guide](./CONFIGURATION.md#configure-node-startup-taint) for more details.

For EKS managed node groups, add the taint to your node group configuration (more details in [this documentation](https://docs.aws.amazon.com/eks/latest/userguide/node-taints-managed-node-groups.html)). For self-managed nodes, [apply the taint using kubectl](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_taint/) when nodes join the cluster.

On Kubernetes 1.37 and later, if the error occurs on nodes the CSI Driver doesn't run on, you can [keep Pods that use S3 volumes off those nodes](./CONFIGURATION.md#prevent-scheduling-on-nodes-without-the-driver).

## My Pod is stuck at `Pending` with "s3.csi.aws.com CSI driver is not installed on the node"

With [`preventPodSchedulingIfMissing`](./CONFIGURATION.md#prevent-scheduling-on-nodes-without-the-driver) enabled, the scheduler only places Pods that use S3 volumes on nodes where the CSI Driver has registered. If the Pod stays `Pending`:

- Check that the CSI Driver is running and registered on the nodes you expect:
  ```bash
  $ kubectl get pods -n kube-system -l app=s3-csi-node -o wide
  $ kubectl get csinode <node-name> -o jsonpath='{.spec.drivers[*].name}'
  ```
  The driver doesn't run on nodes that `node.affinity` or `node.nodeSelector` exclude, or on nodes with taints it doesn't tolerate.
- If the Pod is waiting for Cluster Autoscaler to add a node, check that Cluster Autoscaler runs with `--enable-csi-node-aware-scheduling=true`, and that node groups that scale from zero have the `k8s.io/cluster-autoscaler/node-template/csi-driver` tag with `s3.csi.aws.com` in its value.

## Mountpoint pods are failing with "Failed to receive mount options from /comm/mount.sock"

Mountpoint pods are scheduled immediately when a workload's pod is scheduled.
Mountpoint pods wait for the CSI Driver's node service to pass options over a socket.

However, sometimes there may be issues creating the workload pod resulting in the node service never receiving a request from `kubelet` to create volumes.
This results in the Mountpoint pod failing with a log similar to the one below.

```
I0919 20:23:04.064233       1 main.go:64] Trying to receive mount options from /comm/mount.sock
F0919 20:25:04.161506       1 main.go:45] Failed to receive mount options from /comm/mount.sock: failed to accept connection from unix socket /comm/mount.sock: accept unix /comm/mount.sock: i/o timeout
```

One well-known cause of this issue is when <a href="#im-trying-to-use-multiple-s3-volumes-in-the-same-pod-but-my-pod-is-stuck-at-containercreating-status">volumes are specified without using a unique `volumeHandle` value</a>.
There may be other issues related to the volume or pod spec that can lead to the workload pod being stuck in `ContainerCreating`, and the Mountpoint pod failing with this error.

## My workload pods are getting "Transport endpoint is not connected" errors during node drain

This error occurs when workload pods are terminated before the Mountpoint pod that provides their S3 volume mount. To prevent this, the CSI driver implements graceful eviction:

- Mountpoint pods ignore SIGTERM signals and have a 10-minute termination grace period, which ensures the S3 mount stays available during typical workload pod shutdown.
- If any workload pod takes longer than 10 minutes to terminate, it may encounter "Transport endpoint is not connected" errors when the Mountpoint pod is force-killed after its grace period expires.

**Recommendation:** Keep workload pod termination grace periods sufficiently low to ensure graceful shutdown completes within the Mountpoint pod's 10-minute window and the grace period specified in the `drain` operation (e.g. via Karpenter NodePool [settings](https://karpenter.sh/docs/concepts/nodepools/#spectemplatespecterminationgraceperiod)).

## My node drain fails with "cannot delete Pods that declare no controller"

`kubectl drain` refuses to evict the Mountpoint pods, failing with:

```
cannot delete Pods that declare no controller (use --force to override): mount-s3/mp-xxxxx
```

The Mountpoint pods (`mp-*` in the `mount-s3` namespace) have no owning controller, so `kubectl drain` won't evict them without `--force`. Passing `--force` is safe — the Mountpoint pods keep serving the volume during their grace period so workloads shut down first (see ["Transport endpoint is not connected"](#my-workload-pods-are-getting-transport-endpoint-is-not-connected-errors-during-node-drain) above):

```
kubectl drain <node> --ignore-daemonsets --delete-emptydir-data --force
```

[`--delete-emptydir-data`](https://kubernetes.io/docs/reference/generated/kubectl/kubectl-commands#drain) is required because the Mountpoint pods use an [in-memory `emptyDir`](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/e9031e3542fb421ec5a7242a2359a24043b6c6c1/pkg/podmounter/mppod/creator.go#L191-L199) (`/comm`) that `kubectl drain` won't evict otherwise, even with `--force`; `--ignore-daemonsets` is a standard drain flag for the node's DaemonSets, including the driver's `s3-csi-node`.

Note that `--force` does **not** bypass PodDisruptionBudgets. If a workload's PDB does not allow the disruption (for example `maxUnavailable: 0`), the drain stalls with `Cannot evict pod as it would violate the pod's disruption budget.` — that is the PDB protecting your workload. Relax the PDB so the workload can reschedule, rather than deleting its pods to force the drain through.

## Cluster Autoscaler blocked by Mountpoint pods (prior to v2.5.0)

Prior to version v2.5.0, Cluster Autoscaler may stop scaling nodes down due to `mount-s3/mp-*` pods blocking node removal.

**Behavior:** Nodes with MP pods cannot be scaled down, showing logs like:
```
I1216 20:28:55.343278       1 cluster.go:169] Node ip-10-112-14-230.ec2.internal cannot be removed: mount-s3/mp-4c5r7 is not replicated
```

**Recommendation:** Upgrade to Mountpoint S3 CSI driver v2.5.0 or later. The fix adds `cluster-autoscaler.kubernetes.io/daemonset-pod: "true"` annotation to MP pods, allowing the autoscaler to treat them as DaemonSet-managed pods instead of standalone pods that block scale-down.

**Limitation:** Note that this may cause over-provisioning based on the templateNodeInfo mechanism. Overestimation of required pod slots is capped by the distinct S3 PV count (or the number of S3 pods on any running node), see: [podsExpectedOnFreshNode](https://github.com/kubernetes/autoscaler/blob/62b135abda1b345d3faca699d1965729ad3566c8/cluster-autoscaler/simulator/node_info_utils.go#L177) and [how-does-scale-up-work](https://github.com/kubernetes/autoscaler/blob/62b135abda1b345d3faca699d1965729ad3566c8/cluster-autoscaler/FAQ.md#how-does-scale-up-work).

## V3 (daemonset mounter mode)

A pair is one CSI node and one mounter DaemonSet, which run on the same nodes: `s3-csi-node` and `s3-csi-mounter` from the top-level `node` and `mounter` values, and `s3-csi-node-<name>` and `s3-csi-mounter-<name>` for each `additionalDaemonSets` entry. See [MIXED_FLEET_CONFIG.md](MIXED_FLEET_CONFIG.md).

### My node runs more than one `s3-csi-node` Pod

The node matches more than one pair: two or more `additionalDaemonSets` entries, or an entry and the default pair. The driver supports one CSI node and mounter per node. The `s3-csi-node` Pod that started first keeps working on the node, and the others log "another CSI node on this node holds ... node.lock" and wait. The working one logs `multiple running mounter pods found` every 30 seconds, with the mounter that serves the node's mounts. If no mounter serves any of the node's mounts yet, for example on a new node that matched more than one pair from the start, the `s3-csi-node` Pod can't tell which mounter to use, so new mounts on the node fail until only one mounter runs.

To recover:

1. Find the mounter that serves each affected node's mounts, and the pair it belongs to. The working `s3-csi-node` Pod is the one that logs `multiple running mounter pods found`; the others log `node.lock`. It names the mounter after `keep using` (or `Using`):
   ```bash
   $ kubectl get pods -n kube-system -l app=s3-csi-node --field-selector spec.nodeName=<node-name>
   $ kubectl logs -n kube-system <s3-csi-node-pod-name> -c s3-plugin | grep "multiple running mounter pods found" | tail -1
   $ kubectl get pod -n kube-system <mounter-pod-name> -o jsonpath='{.metadata.ownerReferences[0].name}'
   ```
   The last command prints `s3-csi-mounter` for the default pair, or `s3-csi-mounter-<name>` for the `additionalDaemonSets` entry `<name>`. Keep that pair. It may not be the pair of the working `s3-csi-node` Pod; removing that Pod's pair from the node is safe, since the mounts are held by the mounter and the kept pair's `s3-csi-node` Pod takes over when it exits. If no mounter serves the node's mounts, keep any one pair. To keep a different pair, cordon and drain the node first; its mounter then serves no mounts, so you can keep any pair.

   Change the other pairs' placement (`node.nodeSelector` or `node.affinity`, top-level or `additionalDaemonSets.<name>.node`) so only the kept pair matches these nodes. Their mounters have no mounts there, so you don't need to drain these nodes. A placement change also deletes a pair's mounter on every other node it stops matching, as removing an entry does on all of its nodes, so cordon and drain those nodes first.
2. Apply the change (`helm upgrade`, or update the EKS add-on's configuration values), then uncordon any nodes you drained, and check the driver is registered again:
   ```bash
   $ kubectl get csinode <node-name> -o jsonpath='{.spec.drivers[*].name}'
   ```
   <!-- TODO: the EKS add-on path is true once the add-on's configuration schema accepts additionalDaemonSets, which is being added in parallel. -->

### My Pod is stuck at `ContainerCreating` with error "no usable mounter on node"

The S3 volumes on a node are served by the node's mounter Pod (`s3-csi-mounter`, or `s3-csi-mounter-<name>` for an `additionalDaemonSets` entry). While it has none it can use, the node's `s3-csi-node` Pod fails new S3 mounts with this error, which the kubelet retries until it has one. It still unmounts the S3 volumes already on the node, and refreshes the credentials.

To see why the node has no mounter it can use:

```bash
$ kubectl get pods -n kube-system -l app=s3-csi-mounter -o wide
$ kubectl describe pod -n kube-system <mounter-pod-name>
```

- A `Pending` mounter usually doesn't fit on its node: its events show `Insufficient memory` or `Insufficient cpu` when the node has less free than its pair's `mounter.resources.requests`. Free up the node, use larger nodes for that pair, or lower its `resources.requests`.
- More than one mounter Pod on the node means more than one pair matches it: see [My node runs more than one `s3-csi-node` Pod](#my-node-runs-more-than-one-s3-csi-node-pod).

Until a mounter runs, the node's volume limit is its pair's `mounter.maxVolumesPerNode`. When the mounter runs, it becomes that mounter's `maxVolumesPerNode`. On EKS 1.34 and later, and Kubernetes 1.35 and later, the kubelet reads the new limit within 10 seconds. On earlier versions, the kubelet reads it only when `s3-csi-node` starts, so if the `s3-csi-node` Pod logs "the volume limit kubelet has for node", restart it:

```bash
$ kubectl delete pod -n kube-system -l app=s3-csi-node --field-selector spec.nodeName=<node-name>
```

### My Pod fails to mount with "has no cache volume"

The PV requests a local cache (`cache: enabled` in its `volumeAttributes`), but the node's mounter Pod (`s3-csi-mounter`, or `s3-csi-mounter-<name>` for an `additionalDaemonSets` entry) has no cache volume. If the Pod should run on nodes whose pair has a cache, give it a `nodeSelector` or node affinity for them instead. To give this node's mounter a cache:

1. Add `mounter.cache`, or `additionalDaemonSets.<name>.mounter.cache` for the entry whose nodes need it, to the driver's values, and apply the change (`helm upgrade`, or update the EKS add-on's configuration values). See [CACHING.md](CACHING.md).
   <!-- TODO: the EKS add-on path is true once its schema accepts additionalDaemonSets. -->
2. The mounter uses the `OnDelete` update strategy, so replace the mounter Pod on each node that needs the cache. Replacing it breaks every S3 mount on the node, so drain the node first:
   ```bash
   $ kubectl cordon <node-name>
   $ kubectl drain <node-name> --ignore-daemonsets
   $ kubectl delete pod -n kube-system -l app=s3-csi-mounter --field-selector spec.nodeName=<node-name>
   $ kubectl uncordon <node-name>
   ```
   If `kubectl drain` reports "cannot delete Pods with local storage", add `--delete-emptydir-data`.

### My workload Pod gets "Transport endpoint is not connected" errors

The Mountpoint process serving the volume on that node has stopped. Usually the node's mounter Pod (`s3-csi-mounter`, or `s3-csi-mounter-<name>` for an `additionalDaemonSets` entry) restarted or was replaced, which stops every volume that mounter serves. The Pod keeps its broken mount, and the CSI driver doesn't mount it again. The driver reports this once per volume of the Pod, as a `FailedMount` Warning event saying "Mountpoint has stopped; delete and recreate this pod to remount the volume" (check `kubectl describe pod`), and once more if `s3-csi-node` restarts. Events expire after the cluster's event TTL, 1 hour by default, but the node's `s3-csi-node` log repeats the message each time kubelet republishes the volume:

```bash
$ kubectl logs -n kube-system <s3-csi-node-pod-name> -c s3-plugin | grep "Mountpoint has stopped"
```

Each line names the volume and the Pod, usually as `<namespace>/<name> (<uid>)`. Delete and recreate those Pods; when they start again, they get a new mount.

To find out why Mountpoint stopped, check the mounter Pod's logs. The mounter runs Mountpoint in foreground mode, so Mountpoint emits its logs to stdout ([Mountpoint logging](https://github.com/awslabs/mountpoint-s3/blob/main/doc/LOGGING.md)), and every mounter line about a volume starts with `[<pv-name>]`. When a volume's Mountpoint exits, the mounter logs `[<pv-name>] Mountpoint (UID <uid>) exited with code <code>` or `... was killed by signal <signal>`, or `... exited cleanly` for exit code 0. If there is no such line, the whole mounter container stopped, for example because it ran out of memory; check the mounter Pod's `Last State` and its reason (for example `OOMKilled`):

```bash
$ kubectl logs -n kube-system <mounter-pod-name> -c mounter | grep -F '[<pv-name>]'
$ kubectl describe pod -n kube-system <mounter-pod-name>
```

If the mounter container restarted, add `--previous` to read its logs from before the restart. If the mounter Pod was deleted and recreated (for example to finish an upgrade, since the mounter DaemonSet uses the `OnDelete` update strategy, or after its pair stopped matching the node), its earlier logs are only in your cluster's log collection, if you have one.

### My `s3-csi-node` Pod logs "another CSI node on this node holds ... node.lock"

More than one `s3-csi-node` Pod runs on the node, because more than one pair matches it or a second Helm release runs one. Only the first one works on the node; the others wait, serving nothing, until it exits. If more than one pair matches it, see [My node runs more than one `s3-csi-node` Pod](#my-node-runs-more-than-one-s3-csi-node-pod); if a second release runs one, uninstall it. Don't delete `node.lock` in `/var/lib/kubelet/plugins/s3.csi.aws.com/`, since that can let two of them work on the node for a few seconds.
