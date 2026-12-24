# Node autoscaling (Karpenter, Cluster Autoscaler)

Each node runs one Mountpoint Runner, whose memory and CPU requests (`mountpointRunner.resources`) autoscalers count as DaemonSet overhead when they size new nodes. For every autoscaler:

- Give new nodes the [node startup taint](CONFIGURATION.md#configure-node-startup-taint), as shown below.
- Use instance types whose allocatable memory fits the Mountpoint Runner's request plus your workloads. On a node where the Mountpoint Runner doesn't fit, it stays `Pending` and the driver never removes the startup taint, so the node takes no workloads. See [MOUNTPOINT_RUNNER_CONFIG.md](MOUNTPOINT_RUNNER_CONFIG.md#sizing-the-mountpoint-runner-memory-request).

## Karpenter

Set the taint in each NodePool's `spec.template.spec.startupTaints`, not in `taints`:

```yaml
apiVersion: karpenter.sh/v1
kind: NodePool
spec:
  template:
    spec:
      startupTaints:
        - key: s3.csi.aws.com/agent-not-ready
          effect: NoExecute
```

EKS Auto Mode uses Karpenter NodePools too. The driver runs on nodes of its built-in `general-purpose` NodePool, but that NodePool doesn't carry the startup taint, and you can't add it. Run Pods that use S3 volumes on your own NodePool with the taint.

Known limitations:

- Karpenter doesn't know the S3 volume limit of a node it hasn't launched yet, so a burst of Pods that each use their own S3 volume can scale out slowly. See [#1102](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/1102), and upstream [aws/karpenter-provider-aws#9996](https://github.com/aws/karpenter-provider-aws/issues/9996).
- Karpenter's scheduling simulation ignores [`preventPodSchedulingIfMissing`](CONFIGURATION.md#prevent-scheduling-on-nodes-without-the-driver), but kube-scheduler still applies it on Karpenter nodes. See [kubernetes-sigs/karpenter#3757](https://github.com/kubernetes-sigs/karpenter/issues/3757).

## Cluster Autoscaler

Taint the node groups, for example with [EKS Managed Node Group taints](https://docs.aws.amazon.com/eks/latest/userguide/node-taints-managed-node-groups.html), and run Cluster Autoscaler with `--startup-taint=s3.csi.aws.com/agent-not-ready`, so that it knows the driver removes the taint. Without it, Cluster Autoscaler doesn't scale a tainted node group up from zero for Pods that don't tolerate the taint.

When a node group scales from zero, Cluster Autoscaler sizes the node from its instance type's full memory, so it can pick an instance type whose allocatable memory is too small for the Mountpoint Runner. Check that every node group's instance types fit it.

Until Cluster Autoscaler has seen a node of a node group, it doesn't know the S3 volume limit of that group's nodes. So the first scale-up from zero after Cluster Autoscaler starts adds nodes in several rounds, which is slow. Later scale-ups use the limit of a node it has seen. Optionally, to avoid the slow first scale-up, keep at least one node in the node group.

If you set `preventPodSchedulingIfMissing`, Cluster Autoscaler needs more configuration; see [Prevent scheduling on nodes without the driver](CONFIGURATION.md#prevent-scheduling-on-nodes-without-the-driver).
