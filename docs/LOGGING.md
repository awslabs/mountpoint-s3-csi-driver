# Logging of Mountpoint for Amazon S3 CSI Driver

The CSI Driver consists of two main components deployed to your cluster, the node component and the mounter component.
This document explains which component you should look at in different scenarios,
and it also explains how to obtain logs for these components.
See [Architecture of Mountpoint for Amazon S3 CSI Driver](./ARCHITECTURE.md)
for more details on the architecture of the CSI Driver.

The commands below assume the CSI Driver is installed in the `kube-system` namespace.

## The Node Component (`aws-s3-csi-driver`)

The node component is responsible for communication with kubelet running on the node
by implementing [CSI Node Service RPC](https://github.com/container-storage-interface/spec/blob/master/spec.md#node-service-rpc).
It mounts the FUSE filesystem for each volume and passes it to the node's mounter Pod, which starts Mountpoint for the volume,
and then bind mounts the volume into each workload that uses it.
The node component is also responsible for updating AWS credentials periodically.

If your workload fails to start, you can check the logs of the node component for potential errors,
in particular for failures that happen before Mountpoint is started, such as AWS credential errors.

You can get the logs of all node components in your cluster by running:

```bash
$ kubectl logs -n kube-system -c s3-plugin -l app=s3-csi-node
```

Alternatively, you can get the logs on a specific node by running:

```bash
$ NODE_NAME=my-node
$ DRIVER_POD=$(kubectl get pods -n kube-system -l app=s3-csi-node --field-selector spec.nodeName=${NODE_NAME} --no-headers -o custom-columns=":metadata.name")
$ kubectl logs -n kube-system -c s3-plugin ${DRIVER_POD}
```

See [architecture of the node component](./ARCHITECTURE.md#the-node-component-aws-s3-csi-driver) for more details.

## The Mounter Component (`aws-s3-csi-mounter`)

The mounter component runs Mountpoint to provide the filesystem for your Amazon S3 bucket.
It's deployed as a DaemonSet, `s3-csi-mounter` (or `s3-csi-mounter-<name>` for an [`additionalDaemonSets`](./MIXED_FLEET_CONFIG.md) entry),
and the one mounter Pod on each node runs the Mountpoint processes of every S3 volume mounted on that node.
If for some reason you get an error while accessing your filesystem,
for example because of an AWS credential issue or unsupported filesystem operation,
you can inspect Mountpoint logs to understand what's going on.

The mounter runs Mountpoint in foreground mode, so Mountpoint's logs are in the `mounter` container's logs.
Every line about a volume, from Mountpoint or from the mounter itself, starts with `[<pv-name>]`,
the name of the volume's PersistentVolume. To get the Mountpoint logs of a volume, find the node its workload runs on,
then filter that node's mounter logs by the PersistentVolume name:

```bash
$ NODE_NAME=$(kubectl get pod -n my-namespace my-workload-pod -o jsonpath='{.spec.nodeName}')
$ PV_NAME=$(kubectl get pvc -n my-namespace my-pvc -o jsonpath='{.spec.volumeName}')
$ MOUNTER_POD=$(kubectl get pods -n kube-system -l app=s3-csi-mounter --field-selector spec.nodeName=${NODE_NAME} --no-headers -o custom-columns=":metadata.name")
$ kubectl logs -n kube-system -c mounter ${MOUNTER_POD} | grep -F "[${PV_NAME}]"
```

If the mounter container restarted, add `--previous` to read its logs from before the restart.
If the mounter Pod was deleted and recreated, its earlier logs are only in your cluster's log collection, if you have one.

If a volume fails to mount, the `FailedMount` event on the workload Pod (see `kubectl describe pod`) includes the end of Mountpoint's error output (stderr) and the command to get the volume's logs.

The mounter's own log verbosity is set with `mounter.logLevel` in your Helm values. Mountpoint's verbosity is set with mount options in your PersistentVolume, such as `debug` and `debug-crt`.
For more details about Mountpoint logging and the configuration options available, please refer to [Mountpoint's logging documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/LOGGING.md).

See [Troubleshooting](./TROUBLESHOOTING.md#my-workload-pod-gets-transport-endpoint-is-not-connected-errors) for how to find out why a volume's Mountpoint stopped.

## Log lines to look for

These lines are worth searching for, or setting up log-based alarms on (for example, CloudWatch Logs metric filters with Container Insights).

In the mounter log (`-c mounter`):

* `Status: ...`, every 30 seconds: how many Mountpoint processes are running against `max_volumes_per_node`, each one's memory and cache share, and every volume on the node with the UID its Mountpoint runs as, for example `mounts=[my-pv:65537]`.
* `[<pv-name>] Mountpoint (UID <uid>) exited with code <code>` or `[<pv-name>] Mountpoint (UID <uid>) was killed by signal <signal>`: the volume's Mountpoint stopped. The lines before it, starting with the same `[<pv-name>]`, show why. A Mountpoint that stops after its volume was mounted leaves the volume broken in every Pod using it on that node, see [Troubleshooting](./TROUBLESHOOTING.md#my-workload-pod-gets-transport-endpoint-is-not-connected-errors). `[<pv-name>] Mountpoint (UID <uid>) exited cleanly` is a normal unmount.

In the node component's log (`-c s3-plugin`):

* `Mountpoint has stopped; delete and recreate this pod to remount the volume`: a Pod still uses a volume whose Mountpoint stopped. See [Troubleshooting](./TROUBLESHOOTING.md#my-workload-pod-gets-transport-endpoint-is-not-connected-errors).
* `image mismatch on node`: the node component and the mounter on that node run different images, usually after an upgrade. Mounts are still served; the line says how to update the mounter.
* `multiple running mounter pods found`: the node matches more than one mounter DaemonSet. See [Troubleshooting](./TROUBLESHOOTING.md#my-node-runs-more-than-one-s3-csi-node-pod).
* `another CSI node on this node holds`: a second node component on the node waits, serving nothing. See [Troubleshooting](./TROUBLESHOOTING.md#my-s3-csi-node-pod-logs-another-csi-node-on-this-node-holds--nodelock).
* `the volume limit kubelet has for node`: kubelet schedules S3 volumes on the node against an old volume limit. The line says how to fix it.
