# Installing Mountpoint for Amazon S3 CSI Driver

## Prerequisites

* Kubernetes Version >= 1.32
* A [supported Operating System (OS)](/README.md#distros-support-matrix) with **x86-64** or **arm64** architectures.
* Room on each node for the Mountpoint Runner Pod, which runs every Mountpoint process on the node. By default it requests 4Gi of memory and 500m of CPU on every node that runs the driver, and each node mounts up to 4 S3 volumes. See [MOUNTPOINT_RUNNER_CONFIG.md](MOUNTPOINT_RUNNER_CONFIG.md) to size them.

### Cluster setup (optional)

<details>
<summary>Set up an Amazon EKS cluster with eksctl</summary>

If you don't have an existing cluster, you can follow these steps to setup an Amazon EKS cluster using [eksctl](https://eksctl.io/).

- Set a cluster-name and a region:

```bash
export CLUSTER_NAME=mountpoint-s3-csi-cluster
export REGION=us-west-2
```

- Create the cluster

```bash
eksctl create cluster \
  --name $CLUSTER_NAME \
  --region $REGION \
  --with-oidc \ # To enable IAM Roles for Service Accounts (IRSA)
  ...
```

See [eksctl documentation](https://eksctl.io/getting-started/) for more details on the configuration you can use while creating your cluster.

- Setup kubectl context

> [!NOTE]
> Ensure that you are using [version 2 of the AWS CLI](https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html) for this step.

```bash
aws eks update-kubeconfig --region $REGION --name $CLUSTER_NAME
```

</details>

## Installation

> [!IMPORTANT]
> If you're upgrading from v1 or v2, follow [UPGRADING_TO_V3.md](UPGRADING_TO_V3.md) instead.

This guide installs v3. For v1 or v2, see the installation guide of [v1](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1/docs/INSTALL.md) or [v2](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2/docs/INSTALL.md), which also covers v2's Kustomize manifests. Older major versions may become unsupported: see [Support](/README.md#support).

The S3 CSI Driver is distributed through the following supported channels:
- [**Amazon EKS add-on**](#amazon-eks-managed-add-on), recommended for [Amazon EKS](https://aws.amazon.com/eks/) clusters
- [**Helm repository**](#helm)

> [!WARNING]
> Installing directly from a GitHub branch (`main`, `release-X.Y`, or any other) is not supported. Charts in the GitHub repository may reference unreleased images or contain in-progress changes that are incompatible with published binaries. Please migrate to the Helm repository or EKS Addon installation methods. For more details, please see [GitHub issue #859](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/859).

### Amazon EKS managed add-on

Follow [Deploy the Mountpoint for Amazon S3 driver](https://docs.aws.amazon.com/eks/latest/userguide/s3-csi-create.html) in the Amazon EKS User Guide. It creates the IAM role the driver uses to access Amazon S3, then installs the add-on.

### Helm

- Give the driver access to Amazon S3. See [AWS Credentials](CONFIGURATION.md#aws-credentials) for the options.

- Add the `aws-mountpoint-s3-csi-driver` Helm repository.
```sh
helm repo add aws-mountpoint-s3-csi-driver https://awslabs.github.io/mountpoint-s3-csi-driver
helm repo update
```

- Install the latest release of the CSI Driver.
```sh
helm upgrade --install aws-mountpoint-s3-csi-driver \
    --namespace kube-system \
    aws-mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver
```

> [!NOTE]
> For Amazon EKS users, you need to pass your Role ARN here if you're using IAM roles for service accounts:
>
> ```bash
> $ helm upgrade --install aws-mountpoint-s3-csi-driver \
>    --namespace kube-system \
>    --set node.serviceAccount.annotations."eks\.amazonaws\.com/role-arn"="arn:aws:iam::account:role/csi-driver-role-name" \
>    aws-mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver
> ```

> [!NOTE]
> Restrict the namespace you install the driver into to cluster administrators, because it holds the driver's privileged node Pods, its service accounts and, if you use one, its AWS access key Secret. `kube-system` is normally restricted like this already; a namespace you create is not.

To customize the chart, see [values.yaml configuration](CONFIGURATION.md#valuesyaml-configuration).

<!-- Keeps the old anchor of this section, which the EKS add-on configuration schema and v2 charts link to. -->
<a name="configuring-nodeselector-for-the-controller-component"></a>
#### The controller component

The CSI Driver's [controller component](./ARCHITECTURE.md#the-controller-component-aws-s3-csi-controller) only cleans up after the Mountpoint Pods v2 left on a cluster upgraded to v3. The chart deploys it with `supportLegacyPodMounts: true`, the default. On a new cluster that never ran v1 or v2, you can turn off the legacy support, and the chart then deploys no controller:

```sh
helm upgrade --install aws-mountpoint-s3-csi-driver \
    --namespace kube-system \
    --set supportLegacyPodMounts=false \
    --set supportLegacySystemDMounts=false \
    aws-mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver
```

If you keep it, you can use `controller.nodeSelector` to run it apart from the nodes running workloads, as it can delete Pods in the `mount-s3` namespace, and with `experimental.reserveHeadroomForMountpointPods` it can patch any Pod in the cluster.

### Once Mountpoint for Amazon S3 CSI Driver has been deployed, verify the pods are running:

```sh
$ kubectl get pods -n kube-system -l app.kubernetes.io/name=aws-mountpoint-s3-csi-driver
NAME                                 READY   STATUS    RESTARTS   AGE
s3-csi-controller-79f7fb99c8-7jjjz   1/1     Running   0          26m
s3-csi-mountpoint-runner-4xk2p       1/1     Running   0          26m
s3-csi-mountpoint-runner-q8n5v       1/1     Running   0          26m
s3-csi-node-jj7rz                    3/3     Running   0          26m
s3-csi-node-zwfp6                    3/3     Running   0          26m
```

Each node runs one `s3-csi-node` Pod and one `s3-csi-mountpoint-runner` Pod. `s3-csi-controller` only runs with `supportLegacyPodMounts: true`.

### Deploying an example application using an Amazon S3 volume

Follow the [README for examples](../examples/kubernetes/static_provisioning/README.md) on using the CSI Driver. To configure your own PVs, see [Configuring PVs](CONFIGURATION.md#configuring-pvs).

## Upgrading

To upgrade to a newer v3 release, roll back, or change the configuration, see [UPGRADING.md](UPGRADING.md). If you're upgrading from v1 or v2, follow [UPGRADING_TO_V3.md](UPGRADING_TO_V3.md) instead.

> [!IMPORTANT]
> When upgrading the CSI Driver, the [Mountpoint Runner Pods](ARCHITECTURE.md#the-mountpoint-runner-component-aws-s3-csi-mountpoint-runner) keep running the previous version to avoid disrupting your active workloads, because replacing a node's Mountpoint Runner Pod ends every mount on it. A node's Mountpoint Runner moves to the new version when its Pod is replaced, by recycling the node or replacing the Mountpoint Runner in place: see [Replacing a node's Mountpoint Runner Pod](UPGRADING.md#replacing-a-nodes-mountpoint-runner-pod).

## Uninstalling Mountpoint for Amazon S3 CSI Driver

> [!WARNING]
> Uninstalling removes the Mountpoint Runner Pods, which ends every S3 mount in the cluster. Stop the workloads that use S3 volumes first.

### Removing the Amazon EKS managed add-on

Follow [Remove the Mountpoint for Amazon S3 Amazon EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/removing-s3-csi-eks-add-on.html) in the Amazon EKS User Guide.

### Uninstalling with Helm

```bash
helm uninstall aws-mountpoint-s3-csi-driver --namespace kube-system
```
