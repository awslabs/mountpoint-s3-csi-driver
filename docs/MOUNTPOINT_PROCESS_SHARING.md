# Mountpoint Process Sharing in Mountpoint for Amazon S3 CSI Driver

When several Pods on the same node use the same S3 PersistentVolume, the CSI Driver runs one [Mountpoint for Amazon S3](https://github.com/awslabs/mountpoint-s3) process for that volume and shares it between them, instead of starting one process per Pod. This saves the memory, CPU and connections to S3 that a second process would use.

## How it works

One `s3-csi-mountpoint-runner` Pod runs on each node and hosts every Mountpoint process on that node, one `mount-s3` process per PersistentVolume mounted there.

```mermaid
graph LR;
    MP["mount-s3 for PV s3-pv<br/>(in s3-csi-mountpoint-runner)"]
    P1[Workload Pod 1]
    P2[Workload Pod 2]
    P3[Workload Pod 3]
    P1 --> MP
    P2 --> MP
    P3 --> MP
```

* **The first Pod** on a node to use a PersistentVolume starts a Mountpoint process for it.
* **Each later Pod** on that node that uses the same PersistentVolume is given the same Mountpoint process, if it is [compatible](#when-pods-share-a-mountpoint-process).
* **When the last Pod** on the node that uses the volume stops, the driver unmounts the volume and the Mountpoint process exits.

Sharing is per node and per PersistentVolume:

* Pods on different nodes always use different Mountpoint processes.
* Different PersistentVolumes always use different Mountpoint processes, even if they point to the same bucket and prefix.

## When Pods share a Mountpoint process

Pods on the same node share a Mountpoint process only if they use the same PersistentVolume and all of the following match:

* **Mount options.** These come from the PersistentVolume, so they are the same for every Pod using it, except for two settings that come from the Pod:
  * **Read-only access.** A Pod that mounts the volume read-only, with `readOnly: true` under `persistentVolumeClaim` in its `volumes`, can't share a process with a Pod that mounts it read-write. `readOnly` in a container's `volumeMounts` doesn't affect sharing, because kubelet applies it to that container's mount only.
  * **`fsGroup`.** The `fsGroup` in each Pod's security context must be the same, or unset in all of them.

  The PersistentVolume's mount options are fixed on a node when the volume is first mounted there. After you edit them, Pods already running keep the old options, and a new Pod on that node mounts only once every Pod using the volume there is gone. On other nodes, new Pods mount with the new options. To change a PersistentVolume's mount options, create a new PersistentVolume, as [Using different PV configuration values](CONFIGURATION.md#using-different-pv-configuration-values) shows.
* **Authentication source** (`authenticationSource` in the volume attributes, `driver` or `pod`). Since this is set on the PersistentVolume, it is always the same.
* **For pod-level credentials** (`authenticationSource: pod`), each Pod must also have the same:
  * namespace,
  * service account,
  * IAM role ARN: the service account's `eks.amazonaws.com/role-arn` annotation for IRSA, or none for EKS Pod Identity. The annotation's role is fixed when the volume is first mounted on the node, so after you add, change or remove the annotation, new Pods mount with it only once every Pod using the volume on that node is gone.

  This keeps one workload from reading S3 with another workload's credentials. With driver-level credentials, the namespace and service account don't matter, because the Mountpoint process uses the driver's credentials for every Pod.

### When a Pod can't share

If a Pod uses a PersistentVolume that already has a Mountpoint process on its node, and any of the settings [above](#when-pods-share-a-mountpoint-process) differ from those of the Pods using that process, the driver doesn't start a second process for the same volume. The Pod stays in `ContainerCreating`, with a `FailedMount` event that names the setting that differs, for example:

```
MountVolume.SetUp failed for volume "s3-pv" : rpc error: code = Internal desc = Could not mount "amzn-s3-demo-bucket" at "...": cannot share mount for volume s3-pv: serviceAccountName mismatch: existing="team-a", incoming="team-b"
```

The kubelet keeps retrying, and the Pod starts once every Pod using the existing Mountpoint process on that node has stopped. Kubernetes doesn't move the Pod to another node, and the scheduler doesn't know about this rule, so a recreated Pod can land on the same node again.

To run workloads with different settings on the same node at the same time, give each its own PersistentVolume, each with its own `volumeHandle`. They can point to the same bucket.

## Things to know

* **Each PersistentVolume needs a unique `volumeHandle`.** Kubernetes identifies a volume on a node by its `volumeHandle`. If two PersistentVolumes with the same `volumeHandle` are used on the same node, the second fails to mount with an error saying the `volumeHandle` is already used on the node by another PersistentVolume.
* **A shared volume counts once against the node's volume limit.** `maxVolumesPerNode` limits distinct PersistentVolumes per node, so a second Pod using a volume that's already mounted on the node doesn't use another slot.
* **Pods sharing a process share its resources.** The memory target is per volume, not per Pod, and every Mountpoint process on the node shares the Mountpoint Runner's CPU. See [Mountpoint Runner Configuration](MOUNTPOINT_RUNNER_CONFIG.md).
