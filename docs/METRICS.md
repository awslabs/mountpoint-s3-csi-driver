# Metrics in Mountpoint S3 CSI Driver

Since Mountpoint for Amazon S3 CSI Driver V2.2,
metrics can be published from the Mountpoint filesystem over OpenTelemetry Protocol (OTLP).

To learn more about the metrics emitted,
visit [Mountpoint's metric documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/METRICS.md).

To use the metrics emitted over OTLP, you'll need an OpenTelemetry receiver.
The next section will show you how to get started with CloudWatch Agent,
deployed as a daemonset using the Amazon CloudWatch Observability Add-on.

## Getting started using Amazon CloudWatch Observability Add-on

The goal of this guide is to provide a quickstart with Mountpoint metrics.
We encourage you to review options for metric collection for your Kubernetes clusters.
In the meantime, here's a quick way to explore Mountpoint metrics.

This guide will assume you already have Mountpoint S3 CSI Driver v2.2 or later installed.

### Installing Amazon CloudWatch Observability Add-on

You can install the add-on using the AWS CLI.

First, you should prepare the CloudWatch Observability Add-on config in the file `cw-observability-conf.json`.
The one below is a minimal configuration that instructs CloudWatch Agent to listen for HTTP OTLP requests.

```json
{
    "agent": {
        "config": {
              "metrics": {
                  "metrics_collected": {
                      "otlp": {
                          "http_endpoint": "0.0.0.0:4318"
                      }
                  }
              }
         }
    }
}
```

Next, create the EKS add-on with the given configration JSON.

```
aws eks create-addon \
  --cluster-name my-cluster \
  --addon-name amazon-cloudwatch-observability \
  --configuration-values file://cw-observability-conf.json
```

EKS will ensure that the add-on is installed and that CloudWatch Agent will now be running on each node.

### Running your workload which uses Mountpoint with metrics

To configure Mountpoint to emit metrics,
you need to pass an OTLP HTTP endpoint to Mountpoint when defining the persistent volume.
Each volume's Mountpoint runs in the Mountpoint Runner Pod on the workload's node (`s3-csi-mountpoint-runner` in the driver's namespace),
so Mountpoint sends metrics from that Pod, over the Pod network.
If you use NetworkPolicies, allow egress from the Mountpoint Runner Pods (label `app=s3-csi-mountpoint-runner`) to the endpoint.

The add-on installation started CloudWatch Agent on the node
and configured a Kubernetes service for the OTLP HTTP endpoint.
Under `mountOptions`, you should configure the endpoint with the correct port
as specified when configuring the CloudWatch Observability Add-on.
An example `mountOptions` entry is shown below.

```yaml
mountOptions:
    # ...
    - otlp-endpoint=http://cloudwatch-agent.amazon-cloudwatch.svc.cluster.local:4318
```

There is an example static provisioning YAML defining a PV, PVC, and Pod spec that uses Mountpoint's OTLP metrics
at `examples/kubernetes/static_provisioning/mountpoint-metrics.yaml`.

Apply this to your cluster using `kubectl apply -f examples/kubernetes/static_provisioning/mountpoint-metrics.yaml`.

At this point, you should get metrics published to CloudWatch Metrics.
It may take some time for them to appear.
They should be published in the `CWAgent` metric namespace by default.
You can view the [`CWAgent` namespace on the AWS Console](https://console.aws.amazon.com/cloudwatch/home#metricsV2?graph=~()&namespace=~'CWAgent).

You may also try visualizing the new metrics using the
[example dashboard in Mountpoint's metric documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/METRICS.md).

### Metrics for each volume

Mountpoint sends its metrics with no labels for the volume,
and every Mountpoint on a node sends them from the same Mountpoint Runner Pod,
so the collector can't tell the volumes on a node apart.
To see one volume's metrics, add `log-metrics` to the `mountOptions` of its PersistentVolume.
Its Mountpoint then writes its metrics to the Mountpoint Runner log (see [Mountpoint's logging documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/LOGGING.md#metrics)),
on lines that start with the name of the PersistentVolume:

```
[my-pv] 2026-12-08T12:47:29.019375Z  INFO ThreadId(03) mountpoint_s3_fs::metrics: process.memory_usage(B): 30928896
```

With Amazon CloudWatch Container Insights, which sends container logs to the `/aws/containerinsights/<cluster-name>/application` log group,
this CloudWatch Logs Insights query gives each volume's largest memory usage per minute:

```
filter kubernetes.container_name = "mountpoint-runner" and log like /process.memory_usage/
| parse log /^\[(?<pv>[^\]]+)\].*process\.memory_usage\(B\): (?<bytes>\d+)/
| stats max(bytes)/1048576 as max_mib by bin(1m) as minute, pv, kubernetes.host
```

## Monitoring the CSI Driver

The CSI Driver doesn't publish metrics of its own.
You can monitor it with the metrics your cluster already collects,
with Prometheus (from kube-state-metrics, kubelet and cAdvisor) or with Amazon CloudWatch Container Insights:

| What to watch | Prometheus | Container Insights |
|---|---|---|
| The Mountpoint Runner restarted. This stops every S3 volume on the node, while the workload Pods stay `Running` and `Ready` (see [Troubleshooting](./TROUBLESHOOTING.md#my-workload-pod-gets-transport-endpoint-is-not-connected-errors)). | `kube_pod_container_status_restarts_total{container="mountpoint-runner"}` goes up | `pod_number_of_container_restarts` for the `s3-csi-mountpoint-runner` Pods goes up |
| The Mountpoint Runner's memory is high. Every Mountpoint on a node shares the Mountpoint Runner container's memory, see [MOUNTPOINT_RUNNER_CONFIG.md](./MOUNTPOINT_RUNNER_CONFIG.md). Under `equalSplit`, the Mountpoints together target about the container's memory request, so usage near or above it means the node may run short of memory. | `container_memory_working_set_bytes{container="mountpoint-runner"}` against `kube_pod_container_resource_requests{container="mountpoint-runner", resource="memory"}` | `pod_memory_working_set` for the `s3-csi-mountpoint-runner` Pods, against `mountpointRunner.resources.requests.memory` |
| The Mountpoint Runner ran out of memory. | `kube_pod_container_status_last_terminated_reason{container="mountpoint-runner", reason="OOMKilled"}`, or cAdvisor's `container_oom_events_total{container="mountpoint-runner"}` above 0 | `pod_container_status_terminated_reason_oom_killed` for the `mountpoint-runner` container |
| The node is short of memory or disk. The kubelet then evicts Pods. A cache on the node's disk (`emptyDir`) fills that disk. | `kube_node_status_condition{condition=~"MemoryPressure\|DiskPressure", status="true"}` | `node_status_condition_memory_pressure`, `node_status_condition_disk_pressure` |
| Mounts fail | kubelet's `storage_operation_duration_seconds_count{operation_name="volume_mount", volume_plugin="kubernetes.io/csi:s3.csi.aws.com"}` with a `status` other than `success` | Not collected. Use the `FailedMount` events, or the [log lines](./LOGGING.md#log-lines-to-look-for) |
| Mounts are slow | kubelet's `storage_operation_duration_seconds` (as above) and `csi_operations_seconds{driver_name="s3.csi.aws.com", method_name="/csi.v1.Node/NodePublishVolume"}` histograms | Not collected |

Container Insights doesn't collect kubelet's storage metrics or Kubernetes events.
Kubernetes keeps events for 1 hour by default, so to alarm on `FailedMount` events, export them, for example with an event exporter.
