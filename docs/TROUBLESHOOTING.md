# Troubleshooting

If the CSI Driver is not working as expected, there are some common errors to look out for and this document lists these common errors. If you still experience problems, feel free to [create a GitHub issue](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/new/choose) with all the details.

Regardless of the issue, a good first step would be checking logs from the CSI Driver and Mountpoint by following the [logging guide](./LOGGING.md). Also, [troubleshooting guide of Mountpoint](https://github.com/awslabs/mountpoint-s3/blob/main/doc/TROUBLESHOOTING.md) might be useful as well.

## I'm getting AWS credential or `AccessDenied` errors

First identify which identity the volume is configured to use. The
`authenticationSource` volume attribute is either `driver` (the default when
the attribute is absent) or `pod`:

```bash
NAMESPACE=default
POD=my-pod
PVC=my-s3-pvc

PV=$(kubectl get pvc -n "${NAMESPACE}" "${PVC}" -o jsonpath='{.spec.volumeName}')
kubectl get pv "${PV}" -o jsonpath='{.spec.csi.volumeAttributes.authenticationSource}{"\n"}'
```

Use the following table to determine which Kubernetes service account and AWS
credential mechanisms to inspect:

| `authenticationSource` | Identity to inspect | Supported credential mechanisms |
| --- | --- | --- |
| absent or `driver` | CSI node DaemonSet service account | Kubernetes Secret, IRSA, EKS Pod Identity, or the node instance profile through IMDS |
| `pod` | Workload Pod service account | IRSA or EKS Pod Identity only |

For more details about each mechanism and their load order, see
[AWS Credentials](./CONFIGURATION.md#aws-credentials).

### Check which credentials are available to Mountpoint

At the default log level, the CSI node logs the providers it passes to
Mountpoint. You may see more than one provider. Use the Mountpoint logs
below to check which one it actually used.

```bash
kubectl logs -n kube-system -c s3-plugin -l app=s3-csi-node \
    | grep -E 'credentialprovider|Providing credentials'
```

If the failure occurs after Mountpoint starts, inspect the corresponding
Mountpoint Pod as described in the [logging guide](./LOGGING.md#the-mounter-component--mountpoint-pod-aws-s3-csi-mounter):

```bash
kubectl logs -n mount-s3 mp-...
```

To include AWS Common Runtime credential-provider diagnostics in Mountpoint
logs, add `debug-crt` to the PersistentVolume's `mountOptions` and recreate the
workload Pod so that the volume is mounted again:

```yaml
spec:
  mountOptions:
    - debug-crt
```

You can then narrow the Mountpoint logs to common credential messages:

```bash
kubectl logs -n mount-s3 mp-... \
    | grep -E 'AuthCredentialsProvider|AWSProfile'
```

`debug-crt` is verbose. Remove it after troubleshooting, and review logs before
sharing them outside your organization.

### Validate driver-level credentials

Find the service account used by the CSI node DaemonSet rather than assuming
the default name:

```bash
DRIVER_NAMESPACE=kube-system
DRIVER_SERVICE_ACCOUNT=$(kubectl get daemonset -n "${DRIVER_NAMESPACE}" s3-csi-node \
    -o jsonpath='{.spec.template.spec.serviceAccountName}')
kubectl get serviceaccount -n "${DRIVER_NAMESPACE}" "${DRIVER_SERVICE_ACCOUNT}" -o yaml
```

Then validate the configured mechanism:

- **IRSA:** Confirm that the service account has the
  `eks.amazonaws.com/role-arn` annotation. The role trust policy must use the
  cluster's OIDC provider, allow `sts:AssumeRoleWithWebIdentity`, and match the
  service account subject
  `system:serviceaccount:<namespace>:<service-account>` and audience
  `sts.amazonaws.com`.
- **EKS Pod Identity:** Confirm that the EKS Pod Identity Agent is running and
  that the association matches the cluster, namespace, and service account.
- **Kubernetes Secret:** Confirm that the configured secret exists and contains
  the configured key names without printing their values. The defaults are
  secret `aws-secret` with keys `key_id` and `access_key`:

  ```bash
  kubectl get secret -n "${DRIVER_NAMESPACE}" aws-secret \
      -o go-template='{{range $key, $value := .data}}{{printf "%s\n" $key}}{{end}}'
  ```

  Secret credentials are read only when the CSI Driver starts. Restart the node
  DaemonSet after rotating or replacing the secret.
- **Node instance profile:** Confirm that the node role has the required S3
  permissions and that IMDS is accessible from the CSI Driver Pod. If IMDSv2 is
  required, the instance metadata response hop limit must be at least 2.

If multiple mechanisms are configured, remember that the CSI Driver uses the
documented load order instead of combining permissions from multiple roles.

### Validate pod-level credentials

Confirm that the workload uses the intended service account:

```bash
SERVICE_ACCOUNT=$(kubectl get pod -n "${NAMESPACE}" "${POD}" \
    -o jsonpath='{.spec.serviceAccountName}')
[ -n "${SERVICE_ACCOUNT}" ] || SERVICE_ACCOUNT=default
kubectl get serviceaccount -n "${NAMESPACE}" "${SERVICE_ACCOUNT}" -o yaml
```

For IRSA, apply the same OIDC trust-policy checks described above to the
workload's service account. For EKS Pod Identity, verify the association for
the workload namespace and service account. Driver-level Secrets and node
instance profiles are intentionally ignored when `authenticationSource: pod`
is configured.

Pod-level IRSA also needs an AWS STS region. If node logs contain
`credentialprovider: pod-level: unknown region`, either make IMDS region
detection available or set the `stsRegion` volume attribute explicitly. See
[Configuring the STS region](./CONFIGURATION.md#configuring-the-sts-region).

### Separate credential lookup failures from authorization failures

- Errors such as `NoCredentials`, `CredentialsError`, missing service account
  tokens, or `InvalidIdentityToken` indicate that no usable identity was
  obtained. Check the selected credential mechanism, service account, OIDC or
  Pod Identity association, token injection, and IMDS access.
- If AWS STS denies `AssumeRoleWithWebIdentity`, check the role's trust
  policy and the service account as described above.
- If Amazon S3 returns `AccessDenied`, check the denied action and resource
  against the IAM role policy and the bucket or access point policy. If you
  use the driver's tag-based policy, check the
  [cluster tag isolation troubleshooting table](./CLUSTER_TAG_ISOLATION.md#what-each-mismatch-does)
  for the required credentials, bucket tags, region and ABAC settings.

When opening an issue, include the CSI Driver version, the redacted
PersistentVolume and service account manifests, the selected
`authenticationSource`, and the relevant CSI node and Mountpoint logs. Never
include Secret data, web identity tokens, access keys, or session tokens.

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
