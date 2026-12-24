# Architecture of Mountpoint for Amazon S3 CSI Driver

The Mountpoint for Amazon S3 CSI Driver conforms to the [v1.9.0 version of Container Storage Interface (CSI)](https://github.com/container-storage-interface/spec/blob/v1.9.0/spec.md). The CSI Driver uses [Mountpoint for Amazon S3](https://github.com/awslabs/mountpoint-s3) under the hood to present an Amazon S3 bucket as a storage volume accessible by containers in your Kubernetes cluster.

Every Mountpoint process on a node runs inside one long-lived Pod on that node, the Mountpoint Runner. The Mountpoint Runner is a DaemonSet Pod, so its memory and CPU requests are reserved on every node: the scheduler leaves room for them when it places workloads, and autoscalers such as Karpenter and Cluster Autoscaler include them when they work out whether new workloads fit on a new node. With the [node startup taint](./CONFIGURATION.md#configure-node-startup-taint), workloads also wait to be scheduled on a new node until the driver and its Mountpoint Runner run there.

The CSI Driver consists of three components deployed to your cluster.

## The Node Component (`aws-s3-csi-driver`)

This component is deployed as a Pod to each node in the cluster using the `s3-csi-node` DaemonSet. It implements [CSI Node Service RPC](https://github.com/container-storage-interface/spec/blob/master/spec.md#node-service-rpc) and registers itself with the kubelet running in that node using [sidecars provided by Kubernetes CSI project](https://kubernetes-csi.github.io/docs/sidecar-containers.html). This component implements three RPCs from the CSI:

* `NodePublishVolume` – Called by kubelet whenever there is a Pod running in that node that uses a volume provided by the CSI Driver, and again periodically while the Pod runs. The first call for a volume on a node creates one FUSE mount for it, the *source*, and asks the Mountpoint Runner to start a Mountpoint process that serves it. Every Pod using that volume on the node gets a `bind` mount of the source at its *target* path. In the subsequent calls, this method refreshes the Service Account Tokens (for IRSA and EKS Pod Identity) so that the Mountpoint process can exchange them for temporary AWS credentials.
* `NodeUnpublishVolume` – Called by kubelet whenever the Pod using the volume is descheduled and the volume is no longer needed. This method unmounts the Pod's `bind` mount. When the last Pod using the volume on the node is gone, it also unmounts the source, which makes the Mountpoint process exit, and removes the volume's credentials.
* `NodeGetInfo` – Called by kubelet when it registers the CSI Driver. This method reports how many S3 volumes the node can mount, from the Mountpoint Runner's `maxVolumesPerNode`, and the Kubernetes scheduler doesn't place more on the node.

Pods on the same node that use the same volume share its Mountpoint process if they're compatible with it: the same mount options, authentication source and `fsGroup`, and for Pod-level credentials the same namespace, service account and IAM role. A Pod that isn't compatible fails to mount until every Pod using the volume on that node is gone. See [MOUNTPOINT_PROCESS_SHARING.md](./MOUNTPOINT_PROCESS_SHARING.md).

This component writes each volume's credentials into a directory on the Mountpoint Runner's `comm` volume that only that volume's Mountpoint process can read. For Pod-level credentials, the credential source is fixed when the volume is first mounted on the node, and refreshes keep using it: the IRSA role in the service account's `eks.amazonaws.com/role-arn` annotation, or EKS Pod Identity if the service account has no annotation. With EKS Pod Identity, the role comes from the service account's Pod Identity association, which EKS looks up whenever Mountpoint gets credentials.

When it starts, this component takes a lock so that only one `s3-csi-node` works on a node at a time. It then recovers the volumes already mounted on the node from the files it keeps for each of them, finds the Mountpoint Runner Pod on its node, and removes the node's `s3.csi.aws.com/agent-not-ready` [startup taint](./CONFIGURATION.md#configure-node-startup-taint). Every 2 minutes, it also cleans up volumes whose Mountpoint process or last Pod is gone.

This is what happens when kubelet calls `NodePublishVolume` on the node component:

```mermaid
sequenceDiagram
    participant kubelet as Workload Node<br/>kubelet
    participant csiNode as Workload Node<br/>s3-csi-node<br/>CSI Node Service
    participant runner as Workload Node<br/>s3-csi-mountpoint-runner
    participant kernel as Linux Kernel

    kubelet->>csiNode: NodePublishVolume RPC call
    Note over csiNode: Extract volume information and target path
    Note over csiNode: Lock the volume to prevent concurrent operations
    alt If the source is already mounted
        csiNode->>csiNode: Check the Pod is compatible with the running Mountpoint process
    else If the source is not mounted
        csiNode->>csiNode: Allocate a UID for the volume's Mountpoint process
    end
    csiNode->>csiNode: Write up-to-date service account tokens to the volume's credential directory
    alt If the target is already mounted (just update credentials)
        csiNode-->>kubelet: Return a success response to NodePublishVolume RPC call
    else If the source is already mounted (another Pod shares it)
        csiNode->>kernel: Bind mount from the source path to the target path
        csiNode-->>kubelet: Return a success response to NodePublishVolume RPC call
    else If neither is mounted (perform full mount)
        csiNode->>kernel: Open FUSE device (/dev/fuse)
        kernel-->>csiNode: Return FUSE file descriptor
        csiNode->>kernel: Mount syscall on source path with the obtained FUSE file descriptor
        csiNode->>runner: Send mount options, UID and FUSE file descriptor via Unix socket
        runner->>runner: Spawn Mountpoint process as the UID
        loop Until the source is mounted, the Mountpoint Runner reports an error, or 2 minutes pass
            csiNode->>kernel: Poll for mount success/failure on the source path
        end
        csiNode->>kernel: Bind mount from the source path to the target path
        Note over csiNode: Target path: /var/lib/kubelet/pods/{pod-uuid}/volumes/kubernetes.io~csi/{volume-id}/mount
        csiNode-->>kubelet: Return a success response to NodePublishVolume RPC call
    end
    Note over csiNode: Unlock the volume
    kubelet->>kubelet: Mark Workload Pod as Running
```

If a volume's Mountpoint process dies, for example because the Mountpoint Runner restarted, the Pods using it keep a broken mount: the driver can't remount it under their running containers. The next `NodePublishVolume` returns an error once, so kubelet records a `FailedMount` event on the Pod saying to recreate it, and then succeeds with a warning in the log.

During an upgrade from v1 or v2, this component keeps serving the volumes they mounted, and refreshes their credentials until their Pods are gone. New mounts always use v3. See [UPGRADING_TO_V3.md](./UPGRADING_TO_V3.md).

## The Mountpoint Runner Component (`aws-s3-csi-mountpoint-runner`)

This component is deployed as a Pod to each node in the cluster using the `s3-csi-mountpoint-runner` DaemonSet, next to the node component. It's responsible for receiving mount options from the node component, spawning a Mountpoint process for each volume, and monitoring them. All the Mountpoint processes on a node run inside this Pod and share its resources.

Each Mountpoint process runs as its own non-root user, with no supplementary groups, so volumes are isolated from each other: a Mountpoint process can only read its own credentials and its own cache directory, and can't use the mount socket. The Mountpoint Runner only keeps the Linux capabilities it needs to start processes as those users and, with a cache, to manage their cache directories. Its root filesystem is read-only.

The Mountpoint Runner divides its resources between volumes:

* **Memory** – With `memoryLimitStrategy: equalSplit` (the default), each Mountpoint process gets an equal share of the Mountpoint Runner's memory request as its `--memory-target`. See [MOUNTPOINT_RUNNER_CONFIG.md](./MOUNTPOINT_RUNNER_CONFIG.md).
* **Cache** – With a cache configured, each Mountpoint process whose PV enables the cache (`cache: enabled`) gets its own directory on the node's cache volume, and with `cache.limitStrategy: equalSplit` an equal share of it as its `--max-cache-size`. See [CACHING.md](./CACHING.md).
* **Volumes** – The Mountpoint Runner refuses to start more Mountpoint processes than `maxVolumesPerNode` (default 4). See [Limit S3 volumes per node](./MOUNTPOINT_RUNNER_CONFIG.md#limit-s3-volumes-per-node-maxvolumespernode).

The Mountpoint Runner uses the `OnDelete` update strategy, because replacing it ends every mount on its node. So a `helm upgrade` replaces the node component but leaves each Mountpoint Runner on its previous version and settings. The node component logs a warning when it finds the Mountpoint Runner on an older image, but other Mountpoint Runner setting changes are silent until the Mountpoint Runner Pod is replaced. See [UPGRADING.md](./UPGRADING.md). To give different nodes different Mountpoint Runner settings, see [MIXED_FLEET_CONFIG.md](./MIXED_FLEET_CONFIG.md).

This is what happens inside the Mountpoint Runner when it receives a mount request:

```mermaid
sequenceDiagram
    participant csiNode as Workload Node<br/>s3-csi-node<br/>CSI Node Service
    participant runner as Workload Node<br/>s3-csi-mountpoint-runner
    participant mp as Workload Node<br/>Mountpoint process

    Note over runner: Mountpoint Runner starts and listens on its Unix socket
    csiNode->>runner: Send mount options, UID and FUSE file descriptor via Unix socket
    runner->>runner: Check the UID is free and a volume slot is available
    runner->>runner: Set --memory-target and --max-cache-size for the volume
    opt If the volume uses the cache
        runner->>runner: Create the volume's cache directory, owned by the UID
    end
    runner->>mp: Spawn Mountpoint process as the UID with the FUSE file descriptor
    alt If the Mountpoint Runner refuses the request or Mountpoint fails to start
        runner->>runner: Write the error to the volume's error file
        Note over csiNode: The node component reads the error file and fails NodePublishVolume with it
    end
    loop Run Mountpoint until termination
        Note over mp: Mountpoint serves the volume until it's unmounted
    end
    mp-->>runner: Mountpoint process exits
    runner->>runner: Remove the volume's cache directory and free its volume slot
    opt If Mountpoint exited with an error
        runner->>runner: Write the exit code and the end of its output to the volume's error file
    end
```

The Mountpoint Runner logs each Mountpoint process's output, with each line prefixed by the volume's PV name, for example `[s3-pv]`.

## The Controller Component (`aws-s3-csi-controller`)

This component is deployed as a Pod in the cluster using the `s3-csi-controller` Deployment. In v3 it never creates Pods: it only cleans up after the Mountpoint Pods v2 left on a cluster upgraded to v3. The Helm chart deploys it only with `supportLegacyPodMounts` set (the default). Every 2 minutes, it:

* Removes workloads that no longer exist or have finished from each `MountpointS3PodAttachment`, and marks a Mountpoint Pod with no workloads left so that the node component unmounts it.
* Deletes `MountpointS3PodAttachment`s with no Mountpoint Pods left, completed Mountpoint Pods, v2 Mountpoint Pods left `Pending`, and leftover Headroom Pods.

With `experimental.reserveHeadroomForMountpointPods` also set, it removes v2's headroom scheduling gate from Pods that still carry it. See [UPGRADING_TO_V3.md](./UPGRADING_TO_V3.md#upgrading-workloads-that-use-v2s-headroom-scheduling-gate).
