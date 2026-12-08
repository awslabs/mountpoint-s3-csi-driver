# Logging of Mountpoint for Amazon S3 CSI Driver

The CSI Driver consists of three main components deployed to your cluster.
This document explains which component you should look at in different scenarios,
and it also explains how to obtain logs for these components.
See [Architecture of Mountpoint for Amazon S3 CSI Driver](./ARCHITECTURE.md)
for more details on the architecture of the CSI Driver.

If a workload Pod fails to start, check its events first. A failed mount shows up as a `FailedMount` event with the reason:

```bash
$ kubectl describe pod <pod-name>
```

## The Node Component (`aws-s3-csi-driver`)

The node component is responsible for communication with kubelet running on the node
by implementing [CSI Node Service RPC](https://github.com/container-storage-interface/spec/blob/master/spec.md#node-service-rpc).
It mounts and unmounts volumes, asks the mounter to start a Mountpoint process for each volume, and updates AWS credentials periodically.

If your workload fails to start, you can check the logs of the node component for potential errors.

You can get the logs of all node components in your cluster by running:

```bash
$ kubectl logs -n kube-system -c s3-plugin -l app=s3-csi-node
```

Alternatively, you can get the logs on the node of a specific workload Pod by running:

```bash
$ NODE_NAME=$(kubectl get pod <pod-name> -o jsonpath='{.spec.nodeName}')
$ kubectl logs -n kube-system -c s3-plugin \
    $(kubectl get pod -n kube-system -l app=s3-csi-node --field-selector spec.nodeName=${NODE_NAME} -o name)
```

See [architecture of the node component](./ARCHITECTURE.md#the-node-component-aws-s3-csi-driver) for more details.

## The Mounter Component (`aws-s3-csi-daemonset-mounter`)

The mounter Pod runs every Mountpoint process on its node, one for each volume mounted there.
If for some reason you get an error while accessing your filesystem,
for example because of an AWS credential issue or unsupported filesystem operation,
you can inspect Mountpoint logs to understand what's going on.

The mounter logs the output of each Mountpoint process, with each line prefixed by its volume's PersistentVolume name, for example `[s3-pv]`.
To get the Mountpoint logs of a volume on the node of a specific workload Pod:

```bash
$ NODE_NAME=$(kubectl get pod <pod-name> -o jsonpath='{.spec.nodeName}')
$ kubectl logs -n kube-system \
    $(kubectl get pod -n kube-system -l app=s3-csi-mounter --field-selector spec.nodeName=${NODE_NAME} -o name) | grep -F '[<pv-name>]'
```

Add `--previous` to see the logs from before the mounter restarted.
These commands also work with a [mixed fleet](./MIXED_FLEET_CONFIG.md), as every pair of DaemonSets uses the same `app` labels.

For more detailed Mountpoint logs, add `debug` (and `debug-crt` for the S3 client) to the PersistentVolume's `mountOptions`.
It takes effect when the volume's Mountpoint process next starts on a node, after every Pod using the volume there has stopped.
For more details about Mountpoint logging, please refer to [Mountpoint's logging documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/LOGGING.md).

See [architecture of the mounter component](./ARCHITECTURE.md#the-mounter-component-aws-s3-csi-daemonset-mounter) for more details.

## The Controller Component (`aws-s3-csi-controller`)

The controller component only cleans up after the Mountpoint Pods v2 left on a cluster upgraded to v3,
and, with `experimental.reserveHeadroomForMountpointPods`, removes v2's headroom scheduling gate from Pods.
The chart deploys it only with `supportLegacyPodMounts` set (the default).

You can get the logs of the controller component by running:

```bash
$ kubectl logs -n kube-system -l app=s3-csi-controller
```

See [architecture of the controller component](./ARCHITECTURE.md#the-controller-component-aws-s3-csi-controller) for more details.

## Log levels

To get more detailed logs from the driver itself, raise `node.logLevel` or `mounter.logLevel` (default `4`) in the Helm values.
The mounter uses the `OnDelete` update strategy, so a new `mounter.logLevel` reaches a node only when its mounter Pod is replaced.
