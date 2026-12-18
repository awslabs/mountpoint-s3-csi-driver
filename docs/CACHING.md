# Caching Configuration of Mountpoint for Amazon S3 CSI Driver

[Mountpoint for Amazon S3](https://github.com/awslabs/mountpoint-s3) supports caching file system metadata and object content to reduce cost and improve performance for repeated reads to the same file. See [Mountpoint's caching configuration](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#caching-configuration) for more details about caching.

## Metadata Cache

The `metadata-ttl <SECONDS|indefinite|minimal>` flag in `mountOptions` controls the time-to-live (TTL) for cached metadata entries. It can be set to a positive numerical value in seconds, or to one of the pre-configured values of `minimal` (default configuration when not using a [local](#local-data-cache) or [shared](#shared-cache) data cache) or `indefinite` (metadata entries never expire).

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: s3-pv
spec:
  mountOptions:
    - metadata-ttl indefinite # <SECONDS|indefinite|minimal>
  csi:
    driver: s3.csi.aws.com
    # ...
```

See [Mountpoint's documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#metadata-cache) for more details about metadata cache.

## Local Data Cache

One `s3-csi-mountpoint-runner` DaemonSet Pod runs on each node and hosts all `mount-s3` processes, one per PersistentVolume mounted on the node. All `mount-s3` processes share a single cache volume if configured, with each PV using its own sub-directory. A PV's cache on a node is deleted once no pod there uses the PV. The Mountpoint Runner empties the cache volume at startup and exit, so cached data does not survive Mountpoint Runner restarts.

See [Mountpoint's documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#local-cache) for more details about local cache.

If upgrading from v1/v2 to v3, start with [Upgrading to v3](UPGRADING_TO_V3.md).

### Step 1: Choose how PVs share the cache volume

Mountpoint processes do not know how much cache the other processes use, so without a cap on each PV, one PV can take the cache space that the others need.

`cache.limitStrategy` is required in each `cache` block, and decides where each Mountpoint process gets its `--max-cache-size`: from the PV's mount options (`none`), or from the driver's split of the cache volume (`equalSplit`). Note [`maxVolumesPerNode`](https://kubernetes.io/docs/concepts/storage/storage-limits/) is the limit of S3 volumes per node, and both the scheduler and the driver enforce this limit; setting it to 0 disables the limit. [Sizing the Mountpoint Runner memory request](MOUNTPOINT_RUNNER_CONFIG.md#sizing-the-mountpoint-runner-memory-request) shows how to choose it.

A PV's cache directory is deleted when its Mountpoint process exits or crashes. Until a deletion finishes, the directory still takes one of the node's `maxVolumesPerNode` slots, so the Mountpoint Runner may refuse a new mount.

We recommend `equalSplit` strategy. `equalSplit` gives every PV on a node an equal share of the cache volume. Choose `none` strategy only if PVs on the same node need different cache sizes, or you need to disable the limit on S3 volumes per node (via `maxVolumesPerNode: 0`).

|                                 | `equalSplit` (recommended)                                                                      | `none`                                                                                                                                     |
| ------------------------------- | ----------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
| Each PV's cap                   | 95% of the cache volume ÷ `maxVolumesPerNode`                                                   | the PV's `max-cache-size`, in MiB                                                                                                          |
| A PV that sets `max-cache-size` | ignored, with a warning in the Mountpoint Runner's log                                          | used as set                                                                                                                                |
| A PV without `max-cache-size`   | gets the equal share                                                                            | **no cap**, with a warning in the Mountpoint Runner's log                                                                                  |
| Size the cache volume as        | the largest working set one PV re-reads × `maxVolumesPerNode` ÷ 0.95                            | the sum of the `maxVolumesPerNode` largest `max-cache-size` values ÷ 0.95                                                                  |
| `maxVolumesPerNode`             | must be above 0                                                                                 | can be 0 only if `memoryLimitStrategy` is also `none` (see [the `none` strategy](MOUNTPOINT_RUNNER_CONFIG.md#the-none-strategy))|
| Cost                            | on a node running fewer cache-enabled PVs than `maxVolumesPerNode`, the spare shares stay empty | you size every PV and the volume yourself, and a PV without a cap can fill the volume, which on the node's disk gets workload pods evicted |

The 5% is reserved headroom because Mountpoint evicts cached data only after a write has gone over its cap. `equalSplit` reserves it for you. Under `none`, the driver passes each `max-cache-size` to Mountpoint as set, so the ÷ 0.95 in the table is headroom you add yourself.

#### Under `none` strategy

Since the scheduler counts S3 volumes instead of cache sizes, any `maxVolumesPerNode` of your cache-enabled PVs can land on one node. With `maxVolumesPerNode: 0`, nothing bounds the total cache size.

We highly recommend setting `max-cache-size` on every PV that enables cache:

```yaml
spec:
  mountOptions:
    - max-cache-size 5000   # in MiB
```

Before you switch from `equalSplit` to `none`, give every PV that caches a `max-cache-size`. Your PVs probably don't set it yet, because `equalSplit` ignores it. To add it, create a new PV with it, as [Using different PV configuration values](CONFIGURATION.md#using-different-pv-configuration-values) shows.

### Step 2: Give each node a cache volume

The CSI Driver allows you to configure an [emptyDir](https://kubernetes.io/docs/concepts/storage/volumes/#emptydir) or a [generic ephemeral volume](https://kubernetes.io/docs/concepts/storage/ephemeral-volumes/#generic-ephemeral-volumes) as the cache volume.

Add a `cache` block, with exactly one of `emptyDir` or `ephemeral`, to `mountpointRunner`, or to `additionalDaemonSets.<name>.mountpointRunner` if using `additionalDaemonSets`, for the nodes whose S3 workloads require cache. Here are some examples, with example changes to `values.yaml` for Helm installation method. EKS Add-on users can set the same keys in the add-on's configuration values, as its JSON schema describes. [values.yaml overview](CONFIGURATION.md#valuesyaml-overview) in CONFIGURATION.md shows how to check whether your add-on version accepts them.

An `additionalDaemonSets` entry without a `cache` block copies the top-level `mountpointRunner.cache`. An entry's own `cache` block replaces it whole, and `cache: null` gives the entry no cache. See [How it works](MIXED_FLEET_CONFIG.md#how-it-works) in MIXED_FLEET_CONFIG.md, which also covers a Helm `--reuse-values` caveat for `cache: null`.

| Cache volume                                           | Use it when                                                                  | Cost                                                         |
| ------------------------------------------------------ | ---------------------------------------------------------------------------- | ------------------------------------------------------------ |
| Node disk (`emptyDir`)                                 | you want the simplest setup                                                  | shares the node's disk with other processes                  |
| Memory (`emptyDir` with `medium: "Memory"`)            | you want the lowest latency, and the data you read repeatedly fits in memory | reserves `sizeLimit` of memory on every node                 |
| EBS volume (`ephemeral` with an EBS StorageClass)      | you want the cache to be away from the node's root disk                      | an EBS volume for every node                                 |
| Instance store (`ephemeral` with a local StorageClass) | your nodes have NVMe instance store disks                                    | needs a local volume provisioner, and uses one disk per node |

#### `emptyDir`

You can specify `emptyDir` in the `cache` block to use an `emptyDir` volume as the cache volume:

```yaml
mountpointRunner:
  maxVolumesPerNode: 4
  cache:
    emptyDir:
      sizeLimit: "10Gi"      # each of 4 PVs gets 10 Gi / 4 * 95% = 2432 MiB
    limitStrategy: equalSplit
```

`sizeLimit` sets the maximum size of the `emptyDir` volume. It is required with `equalSplit`, which divides it between the PVs.

On the node's disk, the kubelet enforces `sizeLimit` by evicting the Pod, and it never evicts the `system-node-critical` Mountpoint Runner Pod, so only the cap from Step 1 bounds the cache.

> [!WARNING]
> Choose a `sizeLimit` that fits in the disk's free space and still leaves 15% of the disk free. Otherwise when the cache fills up, kubelet will evict workload pods on that node. With Kubernetes' default thresholds, kubelet evicts pods once the disk has less than 10% free (`nodefs.available`), or less than 15% (`imagefs.available`) if container images are stored on the same disk. Your nodes' kubelet configuration may set other [eviction thresholds](https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/#eviction-thresholds): for example, EKS-optimized Amazon Linux 2023 nodes set [`nodefs.available<10%` and no `imagefs.available` threshold](https://github.com/awslabs/amazon-eks-ami/blob/e0f89b599cf4d51c7305ed359bdb7c908f94ba4b/nodeadm/internal/kubelet/config.go#L116-L120).

`medium` controls the storage medium for the `emptyDir` volume. If not specified, the cache uses the node's default medium (disk, SSD, or network storage). Set it to `"Memory"` to use a `tmpfs` ramdisk instead, which offers lower latency at the cost of consuming node memory.

If you plan to use `"Memory"` medium: you must raise `resources.requests.memory` by `sizeLimit`, as a tmpfs is charged to the Mountpoint Runner's memory. [MOUNTPOINT_RUNNER_CONFIG.md](MOUNTPOINT_RUNNER_CONFIG.md#the-equalsplit-strategy) shows the effect on each PV's memory share.

For example, for a 2Gi cache in memory:

```yaml
mountpointRunner:
  resources:
    requests:
      memory: "6Gi"          # 4Gi + 2Gi tmpfs
      cpu: "500m"
  cache:
    emptyDir:
      sizeLimit: "2Gi"
      medium: "Memory"
    limitStrategy: equalSplit
```

Kubernetes deletes the `emptyDir` when the Mountpoint Runner Pod is removed from the node.

See [Kubernetes's documentation](https://kubernetes.io/docs/concepts/storage/volumes/#emptydir) for more details about `emptyDir`.

#### `ephemeral`

You can specify `ephemeral` in the `cache` block, alongside a StorageClass and a storage size, to use a generic ephemeral volume as the cache volume. The CSI Driver will create a PersistentVolumeClaim (PVC) template within the Mountpoint Runner Pod's volumes, using the configured values and [`ReadWriteOnce` access mode](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#access-modes), to get a unique PVC created for each Mountpoint Runner Pod.

`storageClassName` names the [StorageClass](https://kubernetes.io/docs/concepts/storage/storage-classes/), and `resourceRequests` is the storage size each PVC requests from that StorageClass. Both are required.

The cache volume must let root change file ownership: the Mountpoint Runner makes each PV's cache directory private to that PV's Mountpoint process, and fails to start if it cannot. So NFS with `root_squash` and EFS access points are not supported; EBS and instance store volumes work.

> [!WARNING]
> If a node's cache volume can't be provisioned, for example because `storageClassName` is misspelled or the StorageClass's provisioner isn't installed, its Mountpoint Runner Pod stays `Pending`, and no S3 volume mounts on that node, cached or not. See [My Pod is stuck at `ContainerCreating` with error "no usable Mountpoint Runner Pod on node"](TROUBLESHOOTING.md#my-pod-is-stuck-at-containercreating-with-error-no-usable-mountpoint-runner-pod-on-node).

##### Using EBS CSI Driver to provision an EBS volume dynamically

Using `ephemeral`, you can use the [Amazon Elastic Block Store (EBS) CSI driver](https://github.com/kubernetes-sigs/aws-ebs-csi-driver) to dynamically provision an EBS volume.

First, make sure to install the EBS CSI Driver in your cluster by following their [installation guide](https://github.com/kubernetes-sigs/aws-ebs-csi-driver/blob/master/docs/install.md).

You can then create a StorageClass and replace `cache` block with:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: s3-cache-ebs-sc
provisioner: ebs.csi.aws.com
reclaimPolicy: Delete # delete each volume with its Mountpoint Runner Pod
volumeBindingMode: WaitForFirstConsumer
parameters: # all optional, see https://github.com/kubernetes-sigs/aws-ebs-csi-driver/blob/master/docs/parameters.md for more details
  type: gp3
```

```yaml
mountpointRunner:
  cache:
    ephemeral:
      storageClassName: s3-cache-ebs-sc
      resourceRequests: 40Gi
    limitStrategy: equalSplit
```

With this configuration, once the Mountpoint Runner Pod is scheduled onto a node, the EBS CSI Driver will dynamically provision an EBS volume and attach it to the node for Mountpoint to use as cache. The Mountpoint Runner Pod starts only once the EBS volume is attached, so until then no S3 volume mounts on that node, cached or not.

The EBS volume and the Mountpoint Runner Pod (therefore its ephemeral PVC) will be automatically cleaned up once the Mountpoint Runner Pod is deleted, for example when its node is removed. We highly recommend you use `reclaimPolicy: Delete` in your StorageClass to ensure the EBS volume is cleaned up as part of this process.

##### Using Local Volume Static Provisioner to use local NVMe

Some Amazon EC2 instances offer non-volatile memory express (NVMe) solid state drives (SSD) instance store volumes. You can utilize [Local Volume Static Provisioner](https://github.com/kubernetes-sigs/sig-storage-local-static-provisioner) to use instance store as cache. See [Instance store volume limits for EC2 instances](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instance-store-volumes.html) for more details about instance store support on EC2 instances, and [EKS Persistent Volumes for Instance Store](https://aws.amazon.com/blogs/containers/eks-persistent-volumes-for-instance-store/) on using instance storage in EKS.

The Local Volume Static Provisioner allows you to configure various options. You can find more details in their [Getting started guide](https://github.com/kubernetes-sigs/sig-storage-local-static-provisioner/blob/master/docs/getting-started.md).

As an example, you can configure your [eksctl](https://eksctl.io/) configuration to mount available NVMe instance storage disks at `/dev/disk/kubernetes`:

```yaml
apiVersion: eksctl.io/v1alpha5
kind: ClusterConfig
metadata:
  name: cluster-with-storage
  region: eu-central-1
managedNodeGroups:
  - name: storage-nvme
    desiredCapacity: 2
    instanceType: i3.8xlarge
    amiFamily: AmazonLinux2023
    preBootstrapCommands:
      - |
          cat <<EOF > /etc/udev/rules.d/90-kubernetes-discovery.rules
          # Discover Instance Storage disks so kubernetes local provisioner can pick them up from /dev/disk/kubernetes
          KERNEL=="nvme[0-9]*n[0-9]*", ENV{DEVTYPE}=="disk", ATTRS{model}=="Amazon EC2 NVMe Instance Storage", ATTRS{serial}=="?*", SYMLINK+="disk/kubernetes/nvme-\\\$attr{model}_\\\$attr{serial}", OPTIONS="string_escape=replace"
          EOF
      - udevadm control --reload && udevadm trigger
```

The `i3.8xlarge` instance type provides four NVMe instance storage disks. After applying your changes using `eksctl`, you can install the example EKS NVMe manifest:

```bash
$ kubectl apply -f https://raw.githubusercontent.com/kubernetes-sigs/sig-storage-local-static-provisioner/refs/heads/master/helm/generated_examples/eks-nvme-ssd.yaml
```

This should create a StorageClass named `nvme-ssd` and eight PVs for each local NVMe instance storage disk attached to two instances (four for each instance):

```bash
$ kubectl get sc nvme-ssd
NAME       PROVISIONER                    RECLAIMPOLICY   VOLUMEBINDINGMODE      ALLOWVOLUMEEXPANSION   AGE
nvme-ssd   kubernetes.io/no-provisioner   Delete          WaitForFirstConsumer   false                  17s

$ kubectl get pv
NAME                CAPACITY   ACCESS MODES   RECLAIM POLICY   STATUS      CLAIM   STORAGECLASS   VOLUMEATTRIBUTESCLASS   REASON   AGE
local-pv-12305867   1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          60s
local-pv-12342524   1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          60s
local-pv-30a97d4d   1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          60s
local-pv-5a838bd7   1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          60s
local-pv-743f383d   1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          49s
local-pv-dae2484    1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          49s
local-pv-ea190b38   1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          49s
local-pv-ef5d9823   1769Gi     RWO            Delete           Available           nvme-ssd       <unset>                          49s
```

You can now specify StorageClass `nvme-ssd` in the `cache` block of an `additionalDaemonSets` entry that selects only the NVMe nodes.

```yaml
node:
  nodeSelector:
    alpha.eksctl.io/nodegroup-name: general     # your default node group
# ...
additionalDaemonSets:
  nvme:
    node:
      nodeSelector:
        alpha.eksctl.io/nodegroup-name: storage-nvme
    mountpointRunner:
      maxVolumesPerNode: 4
      cache:
        ephemeral:
          storageClassName: nvme-ssd
          resourceRequests: 1769Gi     # each of 4 PVs gets 1769 Gi / 4 * 95% = 430220 MiB
        limitStrategy: equalSplit
```

Set `resourceRequests` to at most the PV's `CAPACITY` above. The claim binds a whole disk, but `equalSplit` divides `resourceRequests`, not the disk.

Each Mountpoint Runner Pod's claim binds one local PV, so the Mountpoint Runner caches on one disk of its node: an `i3.8xlarge` node uses one of its four. To cache on all of a node's instance store disks, combine them into one RAID0 array that holds the kubelet's directory, and use an `emptyDir` cache instead. Karpenter does this with [`instanceStorePolicy: RAID0`](https://karpenter.sh/docs/concepts/nodeclasses/#specinstancestorepolicy) in the EC2NodeClass, and Amazon Linux 2023 nodes with [`localStorage.strategy: RAID0`](https://awslabs.github.io/amazon-eks-ami/nodeadm/doc/api/#localstorageoptions) under `spec.instance` in nodeadm's NodeConfig.

One thing to note is that, since the local NVMe instance storage disks are local to the nodes, you need to ensure your workload is scheduled onto a node with local NVMe. You can use [`nodeSelector`](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#nodeselector) or [Node affinity](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#affinity-and-anti-affinity) rules to achieve that.

Also note that no node may match both pairs. Once you add an entry, the chart requires `node.nodeSelector`, or a `node.affinity` other than the default, to keep the default pair off the entry's nodes. The chart can't detect every overlap, so check that your labels keep the pairs apart: see the warning in [How it works](MIXED_FLEET_CONFIG.md#how-it-works). In the example above, the `nvme` pair (`s3-csi-node-nvme` and `s3-csi-mountpoint-runner-nvme`) runs only on the `storage-nvme` nodes, and the default pair on the `general` nodes.

For example, this configuration would ensure that your workload is scheduled on a node from the `eksctl` node group `storage-nvme`:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: workload
spec:
  containers:
    # ...
  volumes:
    - name: vol
      persistentVolumeClaim:
        claimName: s3-pvc
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms:
          - matchExpressions:
              - key: alpha.eksctl.io/nodegroup-name
                operator: In
                values:
                  - storage-nvme
          # OR using node name
          # - matchExpressions:
          #     - key: kubernetes.io/hostname
          #       operator: In
          #       values:
          #         - ip-192-0-2-0.region-code.compute.internal
```

Each Mountpoint Runner Pod gets its own PVC for its cache volume, named `<mountpoint-runner-pod>-cache`. Once the Mountpoint Runner Pods are scheduled, check that each PVC is `Bound` to a local NVMe PV:

```bash
$ kubectl get pvc -n kube-system -l s3.csi.aws.com/type=local-ephemeral-cache
```

Note that if a selected node has no local NVMe PV available, its Mountpoint Runner Pod stays `Pending`, and no S3 volume mounts on that node, cached or not. You can `kubectl describe pods -n kube-system -l app=s3-csi-mountpoint-runner` to see if a Mountpoint Runner Pod has any unsatisfied requirements.

Ensure you check [other configurations of Local Volume Static Provisioner](https://github.com/kubernetes-sigs/sig-storage-local-static-provisioner/tree/master?tab=readme-ov-file#user-guide) including [Local Volume Node Cleanup Controller](https://github.com/kubernetes-sigs/sig-storage-local-static-provisioner/blob/master/docs/node-cleanup-controller.md) for volume cleanup and other details.

### Step 3: Enable the cache on a PV

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: s3-pv
spec:
  # ...
  csi:
    driver: s3.csi.aws.com
    volumeHandle: s3-csi-driver-volume
    volumeAttributes:
      bucketName: amzn-s3-demo-bucket
      cache: enabled    # <-- Enable
```

| `cache` value        | Result                |
| -------------------- | --------------------- |
| unset, or `disabled` | no cache              |
| `enabled`            | uses the node's cache |
| anything else        | the PV fails to mount |

> [!WARNING]
> On a node with no configured cache volume, a PV that sets `cache: enabled` will fail to mount. If only some nodes have a cache volume, give the Pods that use such a PV a `nodeSelector` or node affinity for those nodes, as [Running workloads on the right nodes](MIXED_FLEET_CONFIG.md#running-workloads-on-the-right-nodes) describes.

#### Legacy support

The v2 values `emptyDir` and `ephemeral`, and the v1 `cache <dir>` mount option, also turn the cache on with the node's cache volume. Use `cache: enabled` for new PVs. For a PV that still uses a v1 or v2 cache setting, s3-csi-node logs a warning when a pod mounts it. [What changes for a PV that caches](UPGRADING_TO_V3.md#what-changes-for-a-pv-that-caches) says what v3 does with the v1 and v2 cache settings, and [After you upgrade the driver](UPGRADING_TO_V3.md#after-you-upgrade-the-driver) says to keep existing PVs as they are, and how to move one to `cache: enabled` if you need to.

### Verifying the configuration

The Mountpoint Runner logs the warnings in the [Step 1](#step-1-choose-how-pvs-share-the-cache-volume) table each time a PV's Mountpoint starts on a node. It logs its cache strategy when it starts:

```sh
$ kubectl logs -n kube-system <mountpoint-runner-pod> | grep cache.limitStrategy
cache.limitStrategy=equalSplit: each Mountpoint gets --max-cache-size=2432 (95% of this container's cache volume of 10737418240 bytes, divided by maxVolumesPerNode=4).
```

With `none` strategy, the line is `cache.limitStrategy=none: --max-cache-size is left to each PV's mountOptions.` instead. [Verifying the configuration](MOUNTPOINT_RUNNER_CONFIG.md#verifying-the-configuration) shows how to find `<mountpoint-runner-pod>`.

### Changing the cache configuration

The Mountpoint Runner uses the `OnDelete` update strategy, so a changed `cache` block reaches a node only when you replace the node's Mountpoint Runner Pod. A changed top-level `mountpointRunner.cache` also applies to every `additionalDaemonSets` entry that copies it, so replace those entries' Mountpoint Runner Pods too. Replacing a Mountpoint Runner Pod breaks every S3 mount on its node. If you use Helm 4's `--wait` or `--rollback-on-failure`, or deploy with Flux, see [Upgrading with Helm and GitOps tools](UPGRADING.md#upgrading-with-helm-and-gitops-tools) first. After you apply the change with `helm upgrade` or in the EKS add-on's configuration values, replace each node's Mountpoint Runner Pod as [Replacing a node's Mountpoint Runner Pod](UPGRADING.md#replacing-a-nodes-mountpoint-runner-pod) shows.

To give a PV different cache settings, such as turning its cache on or off, see [Using different PV configuration values](CONFIGURATION.md#using-different-pv-configuration-values).

## Shared Cache

When mounting an S3 bucket, you can opt in to a shared cache in [Amazon S3 Express One Zone](https://aws.amazon.com/s3/storage-classes/express-one-zone/). You should use the shared cache if you repeatedly read small objects (up to 1 MB) from multiple compute instances, or the size of the dataset that you repeatedly read often exceeds the size of your local cache. This improves latency when reading the same data repeatedly from multiple instances by avoiding redundant requests to your mounted S3 bucket. To enable shared cache, specify the `cache-xz` flag in `mountOptions` with your directory bucket name:

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: s3-pv
spec:
  mountOptions:
    - cache-xz amzn-s3-demo-bucket--usw2-az1--x-s3
  csi:
    driver: s3.csi.aws.com
    # ...
```

See [Mountpoint's documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#shared-cache) for more details about shared cache.

## Combined Local and Shared Cache

You can opt in to a local cache and shared cache together if you have unused space on your instance, but also want to share the cache across multiple instances. This avoids redundant read requests from the same instance to the shared cache in S3 directory bucket when the required data is cached in local storage, reducing request cost as well as improving performance. To opt in to local and shared cache together, you can specify both the [Local Cache](#local-data-cache) and [Shared Cache](#shared-cache) in your PV:

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: s3-pv
spec:
  mountOptions:
    - cache-xz amzn-s3-demo-bucket--usw2-az1--x-s3
  csi:
    driver: s3.csi.aws.com
    # ...
    volumeAttributes:
      bucketName: amzn-s3-demo-bucket
      cache: enabled
```

See [Mountpoint's documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#combined-local-and-shared-cache) for more details about combined local and shared cache.
