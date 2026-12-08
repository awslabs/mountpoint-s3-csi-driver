# Installing Mountpoint for Amazon S3 CSI Driver

> [!NOTE]
> For the customers using [Amazon Elastic Kubernetes Service (EKS)](https://aws.amazon.com/eks/), we recommend using the official Amazon EKS add-on of Mountpoint for Amazon S3 CSI Driver. See [the Amazon EKS guide](https://docs.aws.amazon.com/eks/latest/userguide/s3-csi.html) for more details.

## Prerequisites

* Kubernetes Version >= 1.32
* A [supported Operating System (OS)](/README.md#distros-support-matrix) with **x86-64** or **arm64** architectures.
* Room on each node for the mounter Pod, which runs every Mountpoint process on the node. By default it requests 4Gi of memory and 500m of CPU on every node that runs the driver, and each node mounts up to 4 S3 volumes. See [MEMORY.md](MEMORY.md) and [Limit S3 volumes per node](CONFIGURATION.md#limit-s3-volumes-per-node-maxvolumespernode) to size them.

## Installation

The S3 CSI Driver is distributed through the following supported channels:
- [**EKS Addon**](#amazon-eks-managed-add-on) (recommended for EKS clusters) — see [Amazon EKS guide](https://docs.aws.amazon.com/eks/latest/userguide/s3-csi.html)
- [**Helm repository**](#helm) — `helm repo add aws-mountpoint-s3-csi-driver https://awslabs.github.io/mountpoint-s3-csi-driver`

> [!WARNING]
> Installing directly from a GitHub branch (`main`, `release-X.Y`, or any other) is not supported. Charts in the GitHub repository may reference unreleased images or contain in-progress changes that are incompatible with published binaries. Please migrate to the Helm repository or EKS Addon installation methods. For more details, please see [GitHub issue #859](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/859).

### Cluster setup (optional)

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

### Configure access to Amazon S3

Assuming you have a cluster created, the next step is to ensure the CSI Driver will be able to access Amazon S3.

There's a few different options for providing credentials for the Mountpoint CSI Driver to use when accessing Amazon S3.
See [AWS Credentials](CONFIGURATION.md#aws-credentials) for instructions and different ways of configuring AWS credentials for accessing Amazon S3.

### Deploy Mountpoint for Amazon S3 CSI Driver

You may deploy the Mountpoint for Amazon S3 CSI Driver via [Amazon EKS managed add-on](https://docs.aws.amazon.com/eks/latest/userguide/eks-add-ons.html#workloads-add-ons-available-eks) or [Helm](https://helm.sh/). [Kustomize](#kustomize-v2-only) installs v2 only.

> [!IMPORTANT]
> When upgrading the CSI Driver, the [mounter Pods](ARCHITECTURE.md#the-mounter-component-aws-s3-csi-daemonset-mounter) keep running the previous version to avoid disrupting your active workloads, because replacing a node's mounter Pod ends every mount on it. A node's mounter moves to the new version when its Pod is replaced: cordon and drain the node, delete its mounter Pod, then uncordon it, or recycle the node.
>
> If you're upgrading from v1 or v2, see [UPGRADING_TO_V3.md](UPGRADING_TO_V3.md) first.

#### Amazon EKS managed add-on

See [the Amazon EKS guide](https://docs.aws.amazon.com/eks/latest/userguide/s3-csi.html) for more details on installing the Amazon EKS managed add-on of Mountpoint for Amazon S3 CSI Driver.

#### Helm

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

Review the [configuration values](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/main/charts/aws-mountpoint-s3-csi-driver/values.yaml) for customizing the Helm chart.

##### The controller component

The CSI Driver's [controller component](./ARCHITECTURE.md#the-controller-component-aws-s3-csi-controller) only cleans up after the Mountpoint Pods v2 left on a cluster upgraded to v3. The chart deploys it with `supportLegacyPodMounts: true`, the default. On a new cluster that never ran v1 or v2, you can turn off the legacy support, and the chart then deploys no controller:

```sh
helm upgrade --install aws-mountpoint-s3-csi-driver \
    --namespace kube-system \
    --set supportLegacyPodMounts=false \
    --set supportLegacySystemDMounts=false \
    aws-mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver
```

If you keep it, you can use `controller.nodeSelector` to run it apart from the nodes running workloads, as it can delete Pods in the `mount-s3` namespace.

#### Kustomize (v2 only)

The Kustomize manifests are pinned to v2 and don't install v3. To install v3, use Helm or the EKS add-on. To install v2 with Kustomize, pin the version with `ref`:

```sh
kubectl apply -k "github.com/awslabs/mountpoint-s3-csi-driver/deploy/kubernetes/overlays/stable/?ref=v2.9.2"
```

#### Once Mountpoint for Amazon S3 CSI Driver has been deployed, verify the pods are running:

```sh
$ kubectl get pods -n kube-system -l app.kubernetes.io/name=aws-mountpoint-s3-csi-driver
NAME                                 READY   STATUS    RESTARTS   AGE
s3-csi-controller-79f7fb99c8-7jjjz   1/1     Running   0          26m
s3-csi-mounter-4xk2p                 1/1     Running   0          26m
s3-csi-mounter-q8n5v                 1/1     Running   0          26m
s3-csi-node-jj7rz                    3/3     Running   0          26m
s3-csi-node-zwfp6                    3/3     Running   0          26m
```

Each node runs one `s3-csi-node` Pod and one `s3-csi-mounter` Pod. `s3-csi-controller` only runs with `supportLegacyPodMounts: true`.

### Deploying an example application using an Amazon S3 volume

Follow the [README for examples](https://github.com/awslabs/mountpoint-s3-csi-driver/tree/main/examples/kubernetes/static_provisioning) on using the CSI Driver.

### Uninstalling Mountpoint for Amazon S3 CSI Driver

> [!WARNING]
> Uninstalling removes the mounter Pods, which ends every S3 mount in the cluster. Stop the workloads that use S3 volumes first.

Uninstall the self-managed Mountpoint for Amazon S3 CSI Driver with either Helm or Kustomize, depending on your installation method. If you are using the driver as an Amazon EKS add-on, see the [Amazon EKS documentation](https://docs.aws.amazon.com/eks/latest/userguide/managing-add-ons.html).

#### Helm

```bash
helm uninstall aws-mountpoint-s3-csi-driver --namespace kube-system
```

#### Kustomize

```bash
kubectl delete -k "github.com/awslabs/mountpoint-s3-csi-driver/deploy/kubernetes/overlays/stable/?ref=<YOUR-CSI-DRIVER-VERSION-NUMBER>"
```

> [!WARNING]
> Executing this command will delete a service account `s3-csi-driver-sa` from your cluster, which may cause problems when installing the driver again on a Amazon EKS cluster (the re-created account won't include the `eks.amazonaws.com/role-arn` annotation). Please refer to [eksctl documentation](https://eksctl.io/usage/iamserviceaccounts/) for details of how to re-create the service account in this case.
