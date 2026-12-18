# Configuring the Mountpoint for Amazon S3 CSI Driver

This document covers how to configure the CSI driver: be it through driver install-time configuration or in the volume specs.

Most Mountpoint-specific configuration can be found in [the Mountpoint documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md) and should be specified as `mountOptions`.
One notable exception is for Mountpoint's local data caching: the driver's Helm values can give each node a cache volume, and a PV turns the cache on with the `cache` volume attribute. See the dedicated [Mountpoint S3 CSI driver caching documentation](CACHING.md) for more information on cache configuration.
Mountpoint's memory usage is configured through the driver's Helm values. See the dedicated [Mountpoint S3 CSI driver memory documentation](MEMORY.md) for how to size it.

## AWS Credentials

The driver requires IAM permissions to access your Amazon S3 bucket.
We recommend using [Mountpoint's suggested IAM permission policy](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#iam-permissions).
Alternatively, you can use the AWS managed policy AmazonS3FullAccess, available at ARN
`arn:aws:iam::aws:policy/AmazonS3FullAccess`, but this managed policy grants more permissions than needed for the
Mountpoint CSI driver. For more details on creating a policy and an IAM role, review
["Creating an IAM policy"](https://docs.aws.amazon.com/eks/latest/userguide/s3-csi.html#s3-create-iam-policy) and
["Creating an IAM role"](https://docs.aws.amazon.com/eks/latest/userguide/s3-csi.html#s3-create-iam-role) from the
EKS User Guide.

The Mountpoint CSI Driver can be configured to ingest credentials via two approaches: globally for the entire
Kubernetes cluster, or using credentials assigned to pods.

### Driver-Level Credentials

By setting driver-level credentials, the whole cluster uses the same set of credentials.

Using this configuration, the credentials that are used are set at installation time, either using Service
Accounts, or using Kubernetes secrets.

The CSI Driver uses the following load order for credentials:

1. Kubernetes secrets (not recommended)
2. Driver-Level IAM Roles for Service Accounts (IRSA)
3. Driver-Level EKS Pod Identity
4. Instance profiles

### Driver-Level Credentials with EKS Pod Identity

Configuring [EKS Pod Identity](https://docs.aws.amazon.com/eks/latest/userguide/pod-identities.html) is the recommended way to set up the CSI Driver if you want to use Driver-Level credentials in an EKS Cluster.
For non-EKS clusters, see [Driver-Level Credentials with IRSA](#driver-level-credentials-with-irsa).

This approach associates your AWS IAM role to a Service Account used by the CSI Driver. The role is then assumed by Mountpoint for all volumes with a `driver` authentication source.

```mermaid
graph LR;
    CSI[CSI Driver]

    P["`Application Pod
    *Driver IAM Credentials*`"]

    SA_D[Service Account - Driver]

    IAM_D[IAM Credentials - Driver]

    PV[Persistent Volume]
    PVC[Persistent Volume Claim]

    P --> PVC

    PVC --> PV

    PV --> CSI

    CSI --> SA_D

    SA_D --> IAM_D

    style IAM_D stroke:#0000ff,fill:#ccccff,color:#0000ff
    style P stroke:#0000ff,fill:#ccccff,color:#0000ff
```

#### Service Account configuration for EKS Clusters

EKS allows using Kubernetes service accounts to authenticate requests to S3 using [EKS Pod Identity](https://docs.aws.amazon.com/eks/latest/userguide/pod-identities.html).
This is supported for both [driver-level identity](#driver-level-credentials-with-eks-pod-identity) and [pod-level identity](#pod-level-credentials).

To create the supporting resources for EKS Pod Identity with driver-level identity:
1. [Set up the Amazon EKS Pod Identity Agent](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-agent-setup.html)
2. Create a Pod Identity association for the service account `s3-csi-driver-sa` by following the [Assign an IAM role to a Kubernetes service account](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-association.html) documentation.
3. [Configure Pods to access AWS services with service accounts](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-configure-pods.html)

### Driver-Level Credentials with IRSA

Configuring [IAM Roles for Service Accounts (IRSA)](https://docs.aws.amazon.com/eks/latest/userguide/iam-roles-for-service-accounts.html) is the recommended way to set up the CSI Driver if you want to use Driver-Level credentials in a non-EKS Cluster.
For EKS clusters, see [Driver-Level Credentials with EKS Pod Identity](#driver-level-credentials-with-eks-pod-identity).

This approach associates your AWS role to a Service Account used by the CSI Driver. The role is then assumed by the CSI Driver for all volumes with a `driver` authentication source.

```mermaid
graph LR;
    CSI[CSI Driver]

    P["`Application Pod
    *Driver IAM Credentials*`"]

    SA_D[Service Account - Driver]

    IAM_D[IAM Credentials - Driver]

    PV[Persistent Volume]
    PVC[Persistent Volume Claim]

    P --> PVC

    PVC --> PV

    PV --> CSI

    CSI --> SA_D

    SA_D --> IAM_D

    style IAM_D stroke:#0000ff,fill:#ccccff,color:#0000ff
    style P stroke:#0000ff,fill:#ccccff,color:#0000ff
```

#### Service Account configuration for EKS Clusters

EKS allows using Kubernetes service accounts to authenticate requests to S3 using [IAM Roles for Service Accounts (IRSA)](https://docs.aws.amazon.com/eks/latest/userguide/iam-roles-for-service-accounts.html).
This is supported for both [driver-level identity](#driver-level-credentials-with-irsa) and [pod-level identity](#pod-level-credentials).

The following section describes how to create the supporting resources for IRSA with driver-level identity.

##### Create an IAM role for use by the CSI driver's service account

The following command will use `eksctl` to create the IAM role that will be used by the CSI driver's service account.
The service account is not created by this command, only the IAM role due to the `--role-only` option.
It will be created when the Mountpoint CSI driver is installed.

> [!IMPORTANT]
> The same service account name (`s3-csi-driver-sa`) must be specified both in this command and when creating a driver
> pod (Helm value `node.serviceAccount.name`).

```
eksctl create iamserviceaccount \
    --name s3-csi-driver-sa \
    --namespace kube-system \
    --cluster $CLUSTER_NAME \
    --attach-policy-arn $ROLE_ARN \
    --approve \
    --role-name $ROLE_NAME \
    --region $REGION \
    --role-only
```

### Driver-Level Credentials with Kubernetes Secrets

For cases where EKS Pod Identity and IAM Roles for Service Accounts (IRSA) are not viable options, Mountpoint CSI Driver also supports sourcing static AWS credentials from Kubernetes secrets.

> [!WARNING]
> We do not recommend using long-term AWS credentials. Instead, we recommend using short-term credentials with EKS Pod Identity or IRSA.


```mermaid
graph LR;
    CSI[CSI Driver]

    P["`Application Pod
    *Kubernetes Secret Credentials*`"]

    KubernetesS[Kubernetes Secret]

    IAM_LT["Long Term IAM Credentials"]

    PV[Persistent Volume]
    PVC[Persistent Volume Claim]

    P --> PVC

    PVC --> PV

    PV --> CSI

    CSI --> KubernetesS

    KubernetesS --> IAM_LT


    style IAM_LT stroke:#0000ff,fill:#ccccff,color:#0000ff
    style P stroke:#0000ff,fill:#ccccff,color:#0000ff
```

The CSI driver will read Kubernetes secrets at `aws-secret.key_id` and `aws-secret.access_key` to pass keys to the driver.
The secret name configurable if installing with helm: `awsAccessSecret.name`, and the installation namespace is
configurable with the `--namespace` helm parameter.

These keys are only read on startup, so must be in place before the driver starts.
The following snippet can be used to create these secrets in the cluster:

```
kubectl create secret generic aws-secret \
    --namespace kube-system \
    --from-literal "key_id=${AWS_ACCESS_KEY_ID}" \
    --from-literal "access_key=${AWS_SECRET_ACCESS_KEY}"
```

To use Kubernetes secrets for authentication, the secret must exist before installation, or the CSI Driver pods must be
restarted to use the secret.

> [!WARNING]
> Kubernetes secrets are not refreshed once read. To update long term credentials stored in Kubernetes secrets, restart the CSI Driver pods.


### Driver-Level Credentials with Node IAM Profiles

> [!NOTE]
> This method relies on [Instance Metadata Service (IMDS)](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-instance-metadata-service.html), and you need to make sure IMDS is accessible by the CSI Driver pods. See [configure the Instance Metadata Service](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-instance-metadata-options.html) for more details on making IMDS accessible.

To use an IAM [instance profile](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_switch-role-ec2_instance-profiles.html),
attach the policy to the instance profile IAM role and turn on access to [instance metadata](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-metadata.html)
for the instance(s) on which the driver will run.

```mermaid
graph LR;
    CSI[CSI Driver]

    P["`Application Pod
    *Node Instance Profile*`"]

    IAM_Instance["Instance IAM Credentials"]

    PV[Persistent Volume]
    PVC[Persistent Volume Claim]

    P --> PVC

    PVC --> PV

    PV --> CSI

    CSI --> IAM_Instance


    style IAM_Instance stroke:#0000ff,fill:#ccccff,color:#0000ff
    style P stroke:#0000ff,fill:#ccccff,color:#0000ff
```


### Pod-Level Credentials

You can configure Mountpoint CSI Driver to use the credentials associated with the pod's Service Account rather than the
driver's own credentials.

With this approach, a multi-tenant architecture is possible using [EKS Pod Identity](https://docs.aws.amazon.com/eks/latest/userguide/pod-identities.html) or [IAM Roles for Service Accounts (IRSA)](https://docs.aws.amazon.com/eks/latest/userguide/iam-roles-for-service-accounts.html).
Using Pod-Level Credentials with EKS Pod Identity or IRSA authentication allows the Mountpoint CSI Driver to use multiple credentials for each pod.

Configuring [EKS Pod Identity](https://docs.aws.amazon.com/eks/latest/userguide/pod-identities.html) is the recommended way to set up the CSI Driver if you want to use Pod-Level credentials in an EKS Cluster.
For non-EKS clusters, [IAM Roles for Service Accounts (IRSA)](https://docs.aws.amazon.com/eks/latest/userguide/iam-roles-for-service-accounts.html) can be used instead.


> [!NOTE]
> If you configure a driver-level credential source when using `authenticationSource: pod`, it will be ignored.


> [!NOTE]
> Only EKS Pod Identity and IRSA are supported with Pod-Level credentials. You cannot configure Kubernetes secrets or use instance profiles.



```mermaid
graph LR;
    CSI[CSI Driver]

    P["`Application Pod
    *Pod IAM Credentials*`"]

    SA_P[Service Account - Pod]

    IAM_P[IAM Credentials - Pod]

    PV[Persistent Volume]
    PVC[Persistent Volume Claim]

    P --> PVC

    PVC --> PV

    PV --> CSI

    P --> SA_P

    SA_P --> IAM_P


    style IAM_P stroke:#0000ff,fill:#ccccff,color:#0000ff
    style P stroke:#0000ff,fill:#ccccff,color:#0000ff
```

To configure the Mountpoint CSI Driver to use Pod-Level Credentials, configure your PV using `authenticationSource: pod`
in the `volumeAttributes` section:
```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: example-s3-pv
spec:
  capacity:
    storage: 1Gi
  accessModes:
    - ReadWriteMany
  mountOptions:
    - region us-east-1
  csi:
    driver: s3.csi.aws.com
    volumeHandle: example-s3-pv # Must be unique
    volumeAttributes:
      bucketName: amzn-s3-demo-bucket
      authenticationSource: pod # <-- HERE
```

Pods mounting the specified PV will use the pod's own Service Account for EKS Pod Identity or IRSA authentication.

> [!WARNING]
> Pods on the same node that use the same PV share one Mountpoint process. With `authenticationSource: pod`, they must use the same namespace,
> Service Account and IAM role. A pod that differs fails to mount the PV on that node until every pod using it there is gone.
> The Service Account's `eks.amazonaws.com/role-arn` annotation is read when the PV is first mounted on a node. If you add, change or remove it,
> pods already using the PV keep using the old role, and new pods on those nodes fail with `serviceAccountEKSRoleARN mismatch`
> in their `FailedMount` event. A rolling update that keeps old pods running until new ones are ready can therefore stall.
> To switch to the new role, delete every pod that uses the PV on those nodes, for example by scaling the workload to zero and back up, or by draining the nodes and then uncordoning them.


#### Pod-Level Identity Service Account configuration for EKS Clusters

EKS allows using Kubernetes service accounts to authenticate requests to S3 using [EKS Pod Identity](https://docs.aws.amazon.com/eks/latest/userguide/pod-identities.html) or [IAM Roles for Service Accounts (IRSA)](https://docs.aws.amazon.com/eks/latest/userguide/iam-roles-for-service-accounts.html).
This is supported for both [driver-level identity](#driver-level-credentials-with-eks-pod-identity) and [pod-level identity](#pod-level-credentials).

To setup the supporting resources for EKS Pod Identity with pod-level identity:
1. [Set up the Amazon EKS Pod Identity Agent](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-agent-setup.html)
2. Create a Pod Identity association for the pod's service account by following the [Assign an IAM role to a Kubernetes service account](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-association.html) documentation.
3. [Configure Pods to access AWS services with service accounts](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-configure-pods.html)

To setup the supporting resources for IRSA with pod-level identity, create an IAM role for use by the pod's service account:

The following command will use `eksctl` to create the IAM role that will be used by the pod's service account.
The service account is not created by this command, only the IAM role due to the `--role-only` option.

```
eksctl create iamserviceaccount \
    --name s3-pod-sa \
    --namespace $POD_NAMESPACE \
    --cluster $CLUSTER_NAME \
    --attach-policy-arn $ROLE_ARN \
    --approve \
    --role-name $ROLE_NAME \
    --region $REGION \
    --role-only
```

See the [example spec for pod-level identity](https://github.com/awslabs/mountpoint-s3-csi-driver/tree/main/examples/kubernetes/static_provisioning/pod_level_identity.yaml) for how to set up pod-level identity.

### Configuring the STS region

In order to use Pod-Level credentials with IRSA, the CSI Driver needs to know the STS region to request AWS credentials from.
The CSI Driver can normally automatically detect the current region to use as the STS region, but in case it can't,
either troubleshoot the automatic setup, or manually configure the volume's STS region.

#### Troubleshooting the automatic STS region detection

The S3 CSI Driver uses IMDS to detect the EC2 instance's region if not configured manually.
For this to function correctly, IMDS must be enabled on your cluster, and the `HttpPutResponseHopLimit` Metadata Option
must be 2 or greater.
You can detect what the current hop limit is with

`aws ec2 describe-instances --instance-ids i-123456789 --region aa-example-1`.

See the [AWS documentation](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-IMDS-new-instances.html#configure-IMDS-new-instances-instance-settings)
for how to configure the hop limit for new and existing instances.

#### Manually configuring the STS region

You can manually configure the STS region that's used for Pod-Level credentials with the `stsRegion` volume attribute.
This may be required in case the CSI Driver is unable to automatically configure a value.

```yaml
csi:
  driver: s3.csi.aws.com
  volumeHandle: example-s3-pv # Must be unique
  volumeAttributes:
    bucketName: amzn-s3-demo-bucket
    authenticationSource: pod
    stsRegion: us-east-1 # <-- HERE
```

Alternatively, the CSI Driver will detect the `--region` argument specified in the Mountpoint options.

### Cross-account bucket access
Mountpoint's CSI driver supports cross-account bucket access.
Combined with [Pod-Level Credentials](#pod-level-credentials), you have granularity to configure access to different S3 buckets from different AWS accounts in each Kubernetes Pod.

For example, to achieve the following setup:

```mermaid
flowchart LR
    subgraph AWS Account A
        subgraph EKS Cluster
            pod-a[Pod A]
        end
    end

    subgraph AWS Account B
        s3-b[S3 Bucket]
    end

    pod-a --Access--> s3-b
```

| Resource      | ID                  |
| ------------- | ------------------- |
| AWS Account A | 111122223333        |
| AWS Account B | 444455556666        |
| S3 Bucket     | amzn-s3-demo-bucket |

You can either use bucket policies or cross-account EKS Pod Identity/IRSA to access the bucket.

#### Cross-account bucket access using bucket policies
You can grant access Amazon S3 buckets from different AWS accounts using [bucket policies](https://docs.aws.amazon.com/AmazonS3/latest/userguide/bucket-policies.html).

1. Allow Pod A in AWS Account A (`111122223333`) to access S3 Bucket (`amzn-s3-demo-bucket`) in AWS Account B (`444455556666`)
  - Ensure Pod A and its Service Account have EKS Pod Identity or IRSA configured
    ```yaml
    apiVersion: v1
    kind: ServiceAccount
    metadata:
      name: pod-a-sa
      annotations:
        eks.amazonaws.com/role-arn: arn:aws:iam::111122223333:role/pod-a-role
    ---
    apiVersion: v1
    kind: Pod
    metadata:
      name: pod-a
    spec:
      serviceAccountName: pod-a-sa
    ```
  - Attach policy to `arn:aws:iam::111122223333:role/pod-a-role` to access S3 Bucket (`amzn-s3-demo-bucket`)
    ```json
    {
       "Version": "2012-10-17",
       "Statement": [
          {
             "Effect": "Allow",
             "Action": [
                "s3:ListBucket"
             ],
             "Resource": [
                "arn:aws:s3:::amzn-s3-demo-bucket"
             ]
          },
          {
             "Effect": "Allow",
             "Action": [
                "s3:GetObject"
             ],
             "Resource": [
                "arn:aws:s3:::amzn-s3-demo-bucket/*"
             ]
          }
       ]
    }
    ```

2. Attach a bucket policy to S3 Bucket (`amzn-s3-demo-bucket`) in AWS Account B (`444455556666`) to grant permissions for Pod A in AWS Account A (`111122223333`)
```json
{
    "Version": "2012-10-17",
    "Statement": [
        {
            "Effect": "Allow",
            "Principal": {
                "AWS": "arn:aws:iam::111122223333:root"
            },
            "Condition": {
                "StringEquals": {
                    "aws:FederatedProvider": "arn:aws:iam::111122223333:oidc-provider/oidc.eks.region-code.amazonaws.com/id/EXAMPLED539D4633E53DE1B71EXAMPLE",
                    "aws:PrincipalArn": "arn:aws:iam::111122223333:role/pod-a-role"
                }
            },
            "Action": "s3:ListBucket",
            "Resource": "arn:aws:s3:::amzn-s3-demo-bucket"
        },
        {
            "Effect": "Allow",
            "Principal": {
                "AWS": "arn:aws:iam::111122223333:root"
            },
            "Condition": {
                "StringEquals": {
                    "aws:FederatedProvider": "arn:aws:iam::111122223333:oidc-provider/oidc.eks.region-code.amazonaws.com/id/EXAMPLED539D4633E53DE1B71EXAMPLE",
                    "aws:PrincipalArn": "arn:aws:iam::111122223333:role/pod-a-role"
                }
            },
            "Action": "s3:GetObject",
            "Resource": "arn:aws:s3:::amzn-s3-demo-bucket/*"
        }
    ]
}
```
This policy only allows `arn:aws:iam::111122223333:role/pod-a-role` when it's assumed with `AssumeRoleWithWebIdentity` (i.e., EKS Pod Identity, IRSA),
assuming only Pod A in AWS Account A (`111122223333`) is allowed to assume this role, it only allows Pod A in AWS Account A (`111122223333`) to access this bucket.
See [AWS global condition context keys](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_condition-keys.html) for more details on conditions you can use.


#### Cross-account bucket access using EKS Pod Identity
You can grant access Amazon S3 buckets from different AWS accounts by using EKS Pod Identity.
See "How to perform cross account access with Amazon EKS Pod Identity" section in [Amazon EKS Pod Identity: a new way for applications on EKS to obtain IAM credentials](https://aws.amazon.com/blogs/containers/amazon-eks-pod-identity-a-new-way-for-applications-on-eks-to-obtain-iam-credentials) for more details.


#### Cross-account bucket access using IRSA with an identity provider from a different account
You can grant access Amazon S3 buckets from different AWS accounts by using IRSA.
See [Authenticate to another account with IRSA](https://docs.aws.amazon.com/eks/latest/userguide/cross-account-access.html) for more details.

1. [Create an IAM OIDC provider](https://docs.aws.amazon.com/eks/latest/userguide/enable-iam-roles-for-service-accounts.html) in AWS Account B (`444455556666`) for the cluster in AWS Account A (`111122223333`).

2. Create and assign an IAM role in AWS Account B (`444455556666`) that trusts the cluster and the Pod in AWS Account A (`111122223333`)
  - Follow [Assign IAM roles to Kubernetes service accounts](https://docs.aws.amazon.com/eks/latest/userguide/associate-service-account-role.html) to configure the IAM role.
    Ensure to add permissions to access S3 Bucket (`amzn-s3-demo-bucket`).

## values.yaml configuration

### values.yaml overview

The driver is configured at install time through Helm values. The chart's [values.yaml](../charts/aws-mountpoint-s3-csi-driver/values.yaml) lists each value with its default.

If you install the driver as an EKS add-on, set these values in the add-on's configuration values. The add-on accepts only some of them. To see which, run:

```bash
aws eks describe-addon-configuration --addon-name aws-mountpoint-s3-csi-driver --addon-version <version>
```

### Driver node Pods (`node`)

- `node.nodeSelector`: the labels a node needs to run the default pair, `s3-csi-node` and `s3-csi-mountpoint-runner`. [Mixed fleet](#mixed-fleet) entries set their own.
- `node.affinity`: node affinity for the default pair. The default skips Fargate, hybrid nodes and EKS Auto Mode's built-in `system` NodePool. [Mixed fleet](#mixed-fleet) entries set their own.
- `node.tolerations`, `node.tolerateAllTaints` and `node.defaultTolerations`: the taints the node pod and its Mountpoint Runner Pod tolerate. See [Configure driver toleration settings](#configure-driver-toleration-settings).
- `node.podLabels`: extra labels on the `s3-csi-node` Pods.
- `node.podAnnotations`: extra annotations on the `s3-csi-node` Pods.
- `node.updateStrategy`: the update strategy of the `s3-csi-node` DaemonSets. The default, `RollingUpdate` with `maxUnavailable: 10%`, replaces the `s3-csi-node` Pods on 10% of nodes at a time, rounded up, so at least one node. Replacing them doesn't affect active mounts. An [`additionalDaemonSets`](#mixed-fleet) entry merges its `updateStrategy` over this one, so to switch an entry to `OnDelete`, also set its `rollingUpdate` to `null`. The Mountpoint Runner always uses `OnDelete`. For the first upgrade from v2 to v3 with `OnDelete`, see [Upgrade](UPGRADING_TO_V3.md#upgrade).

#### Configure driver toleration settings
Toleration of all taints for the node daemon is set to `true` by default. If you don't want to deploy the driver on all tainted nodes, set `node.tolerateAllTaints` to `false` and add policies to `node.tolerations` for the taints it should tolerate. `node.defaultTolerations`, on by default, also tolerates `CriticalAddonsOnly`, the startup taint and any `NoExecute` taint for 300 seconds.

The Mountpoint Runner DaemonSet inherits these same `node.*` settings, so you configure tolerations once for both driver pods.

Whatever tolerations you give the driver, make sure your workloads are never more tolerant of a `NoExecute` taint than the driver is. Because the driver serves your mounts, a workload that out-tolerates it keeps running after the driver is evicted, on a mount that no longer works.

Prefer giving the driver every toleration your workloads have, with no `tolerationSeconds` limit. If you must use `tolerationSeconds` for a `NoExecute` taint, set the driver's value longer than your workloads' `tolerationSeconds` plus their `terminationGracePeriodSeconds`. That keeps the driver running until your workloads have stopped and their volumes are unmounted; if the driver is evicted first, those mounts are not cleaned up.

#### Configure node startup taint
Taint every node that runs the driver with `s3.csi.aws.com/agent-not-ready:NoExecute` when it joins the cluster. The driver tolerates the taint and removes it once it has registered on the node and its Mountpoint Runner is running. It only does so in the first 10 minutes after `s3-csi-node` finds the Mountpoint Runner, so add the taint when the node joins. Any effect works, but `NoExecute` is recommended. Don't taint nodes the driver doesn't run on, since nothing removes the taint there.

Without the taint, Pods can be scheduled on a new node before the driver registers there. This happens with autoscalers, and also during a node group's rolling update. Until then, the Kubernetes scheduler doesn't know the node's [S3 volume limit](#limit-s3-volumes-per-node-maxvolumespernode), so it can place more S3 volumes there than the limit. The Mountpoint Runner refuses the mounts past the limit, and their Pods stay in `ContainerCreating`.

To set the taint with Karpenter or Cluster Autoscaler, see [AUTOSCALING.md](AUTOSCALING.md). EKS Managed Node Groups [support tainting nodes](https://docs.aws.amazon.com/eks/latest/userguide/node-taints-managed-node-groups.html) at creation.

### Mountpoint Runner Pods (`mountpointRunner`)

- `mountpointRunner.maxVolumesPerNode`: how many distinct S3 volumes one node can mount. See [Limit S3 volumes per node](#limit-s3-volumes-per-node-maxvolumespernode).
- `mountpointRunner.memoryLimitStrategy` and `mountpointRunner.resources`: memory for the Mountpoint Runner. See [MEMORY.md](MEMORY.md).
- `mountpointRunner.cache`: an optional local cache. See [CACHING.md](CACHING.md).
- `mountpointRunner.podLabels` and `mountpointRunner.podAnnotations`: extra labels and annotations on the `s3-csi-mountpoint-runner` Pods.
- `mountpointRunner.logLevel`: the Mountpoint Runner's log verbosity. See [LOGGING.md](LOGGING.md#the-mountpoint-runner-component-aws-s3-csi-mountpoint-runner).

The Mountpoint Runner uses the `OnDelete` update strategy, so a changed Mountpoint Runner setting reaches a node only when its Mountpoint Runner Pod is replaced. See [Changing the configuration](UPGRADING.md#changing-the-configuration).

<!-- TODO: MOUNTPOINT_RUNNER_CONFIG.md (or similar) replaces MEMORY.md, with maxVolumesPerNode, memory and CPU. -->

#### Limit S3 volumes per node (`maxVolumesPerNode`)

`maxVolumesPerNode` sets how many distinct S3 volumes one node can mount at once. The driver advertises it to the Kubernetes scheduler, which places Pods within it, and the Mountpoint Runner refuses mounts past it. The default is 4.

A single Pod that needs more S3 volumes than the limit never schedules on a node that runs the driver: it stays `Pending` with `node(s) exceed max volume count`.

When you raise the limit, also raise the Mountpoint Runner's memory request and cache size, since with `memoryLimitStrategy` and `cache.limitStrategy` set to `equalSplit` each volume gets an equal share of both values. Also check that they still fit your smallest node. See [MEMORY.md](MEMORY.md#sizing-the-mountpoint-runner-memory-request) and [CACHING.md](CACHING.md#step-1-choose-how-pvs-share-the-cache-volume) for more details.

If you are using autoscalers or are creating new nodes, use the [node startup taint](#configure-node-startup-taint) so Pods wait until the driver has registered and its Mountpoint Runner runs. On a new node, the scheduler only sees the limit once the driver has registered there, so before that it can place more S3 volumes there than the limit. To set a different limit on some nodes, give them their own entry; see [Mixed fleet](#mixed-fleet).

### Prevent scheduling on nodes without the driver
On Kubernetes 1.37 and later, the Kubernetes scheduler can keep Pods that use S3 volumes off nodes where the Mountpoint CSI Driver isn't registered, such as nodes that `node.affinity` or `node.nodeSelector` exclude. Otherwise, these Pods can be scheduled on such nodes and get stuck in `ContainerCreating`. To enable it, set `preventPodSchedulingIfMissing` to `true`.

The chart then sets [`preventPodSchedulingIfMissing`](https://kubernetes.io/docs/concepts/storage/storage-limits/) on the `s3.csi.aws.com` CSIDriver object. If the driver isn't registered on any suitable node, the Pod stays `Pending` with `s3.csi.aws.com CSI driver is not installed on the node`.

Keep using the [startup taint](#configure-node-startup-taint) with it. The scheduler doesn't retry a waiting Pod when the driver registers ([kubernetes/kubernetes#144009](https://github.com/kubernetes/kubernetes/issues/144009)). The driver removes the taint only after it registers, and removing the taint makes the scheduler retry the Pod right away.

The field relies on the `VolumeLimitScaling` feature gate, which is enabled by default from Kubernetes 1.37.

If you use Cluster Autoscaler, only enable this when Cluster Autoscaler runs with `--enable-csi-node-aware-scheduling=true`, the default from Cluster Autoscaler 1.37. Node groups that scale from zero also need the `k8s.io/cluster-autoscaler/node-template/csi-driver` tag on the Auto Scaling group or EKS managed node group, with `s3.csi.aws.com` in its comma-separated value. Without the tag, Cluster Autoscaler doesn't scale those node groups up for Pods that use S3 volumes. See the [Cluster Autoscaler AWS documentation](https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/cloudprovider/aws/README.md) for details. Karpenter's scheduling simulation doesn't use the field; see [AUTOSCALING.md](AUTOSCALING.md#karpenter).

### Other values

- `podAnnotations`: annotations on every driver Pod. A Pod's own `podAnnotations` (`node`, `mountpointRunner`, `controller`) win on the same key.
- `imagePullSecrets`: pull secrets for every driver Pod: the `s3-csi-node`, Mountpoint Runner and controller Pods.

For turning the controller off and placing it, see [The controller component](INSTALL.md#the-controller-component). For the other values, see the comments in [values.yaml](../charts/aws-mountpoint-s3-csi-driver/values.yaml).

### Mixed fleet

To give different nodes different Mountpoint Runner settings, add `additionalDaemonSets` entries. See [MIXED_FLEET_CONFIG.md](MIXED_FLEET_CONFIG.md).

## Configuring PVs

### Static Provisioning

The CSI driver supports only static provisioning for an existing S3 bucket.
Supported bucket types include general purpose, directory, and Outposts buckets.
In the 'bucketName' field, provide the full S3 bucket name.
For Outposts buckets, only access point ARN or alias is supported.

To use Static Provisioning, set the `storageClassName` field of your PersistentVolume (PV) and PersistentVolumeClaim (PVC) to `""` (an empty string).
To ensure no other PVCs can claim your PV, you should define a one-to-one mapping using `claimRef`:

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: s3-pv
spec:
  accessModes:
    - ReadWriteMany     # Supported options: ReadWriteMany / ReadOnlyMany
  capacity:
    storage: 1200Gi     # Value is ignored but required by Kubernetes
  storageClassName: ""  # Empty string required for static provisioning
  claimRef:             # To ensure no other PVCs can claim this PV
    namespace: default  # Namespace is required even though it's in "default" namespace.
    name: s3-pvc        # Name of your PVC
  mountOptions:         # Optional: Configure Mountpoint for Amazon S3 flags
    - region us-east-1  # See https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md for all options
  csi:
    driver: s3.csi.aws.com
    volumeHandle: s3-csi-driver-volume  # Must be unique
    volumeAttributes:
      # ----- BUCKET CONFIGURATION -----
      bucketName: amzn-s3-demo-bucket   # Required: S3 bucket name or ARN (for Outpost)

      # ----- AUTHENTICATION CONFIGURATION -----
      # See more details in https://github.com/awslabs/mountpoint-s3-csi-driver/blob/main/docs/CONFIGURATION.md#aws-credentials
      authenticationSource: driver      # Optional: Authentication source [driver (default) | pod]
      stsRegion: us-east-1              # Optional: Region for AWS STS endpoint when using pod-level identity with IRSA

      # ----- LOCAL CACHE CONFIGURATION -----
      # See more details in https://github.com/awslabs/mountpoint-s3-csi-driver/blob/main/docs/CACHING.md
      cache: enabled                    # Optional: [enabled | disabled]. Default: disabled. Needs a cache volume on the node, or the mount fails.

      # ----- ENVIRONMENT VARIABLE CONFIGURATION -----
      # Optional: Pass extra environment variables to the mount-s3 process. Default: none.
      # Supported variables: HTTPS_PROXY, NO_PROXY
      mountpointEnv.HTTPS_PROXY: "http://proxy.example.com:3128"
      mountpointEnv.NO_PROXY: "sts.us-east-1.amazonaws.com"

---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: s3-pvc         # Must match name referenced in PV's claimRef
spec:
  accessModes:
    - ReadWriteMany    # Supported options: ReadWriteMany / ReadOnlyMany
  storageClassName: "" # Empty string required for static provisioning
  resources:
    requests:
      storage: 1200Gi  # Value is ignored but required by Kubernetes
  volumeName: s3-pv    # Must match the name of your PV
```

See [Reserving a PersistentVolume](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#reserving-a-persistentvolume) for more details.

> [!IMPORTANT]
> Ensure that your volumeHandle is unique, since Kubernetes only processes a volume once per `volumeHandle`.
> If multiple PVs use the same `volumeHandle`, only one is processed.
> For more information, see ["I'm trying to use multiple S3 volumes in the same Pod but my Pod is stuck at `ContainerCreating` status"](./TROUBLESHOOTING.md#im-trying-to-use-multiple-s3-volumes-in-the-same-pod-but-my-pod-is-stuck-at-containercreating-status) in our troubleshooting guide.

### Using different PV configuration values

You can't change a PV's `volumeAttributes`, and you shouldn't change its `mountOptions` while Pods use it. To use different values for either, create a new PV and PVC and move your workload to them.

- `volumeAttributes`: Kubernetes rejects edits to a PV's volume source, which holds its `volumeAttributes`, with `spec.persistentvolumesource is immutable after creation` (see [the PV update validation](https://github.com/kubernetes/kubernetes/blob/v1.34.0/pkg/apis/core/validation/validation.go#L2207-L2211) in Kubernetes).
- `mountOptions`: Kubernetes accepts the edit, but the PV's Mountpoint on each node keeps the options it started with. Pods already running keep working, but a new Pod of the PV fails to mount on a node where that Mountpoint still runs, as the end of this section explains.

A new PV keeps your workload running: a PV with a new name gets its own Mountpoint on each node that runs its Pods, so old and new Pods run side by side while a rolling update moves them over. Deleting a PV or PVC deletes nothing in your bucket.

1. Create a new PV and PVC with the new values and new names. Give the PV a new `volumeHandle`, since two PVs with the same `volumeHandle` can't mount on one node, and a `claimRef` naming the new PVC. Wait until the new PVC is `Bound`.

2. Change the `claimName` in the workload's Pod template to the new PVC. A Deployment's, DaemonSet's or StatefulSet's rolling update then moves its Pods to the new PV. Recreate any Pod that no controller owns with the new `claimName`.

3. Check that no Pod uses the old PVC: `Used By` must show `<none>`.

   ```sh
   kubectl describe pvc <old-pvc-name> -n <namespace>
   ```

4. Delete the old PVC, then the old PV. A deletion can't be cancelled, so start only once `Used By` shows `<none>`.

   ```sh
   kubectl delete pvc <old-pvc-name> -n <namespace>
   kubectl delete pv <old-pv-name>
   ```

The new PV starts with an empty cache. During the rollout, a node running Pods of both PVs counts both against [`maxVolumesPerNode`](#limit-s3-volumes-per-node-maxvolumespernode), so a new Pod stays `Pending` if every node it fits on is at the limit. With the cache `limitStrategy` set to `none`, such a node holds both PVs' caches at once, so check that both fit on its cache volume.

You can also edit a PV's `mountOptions`, or recreate the PV and PVC under the same names, but only while no Pod uses the PV. This suits a PVC whose name can't change, such as one from a StatefulSet's `volumeClaimTemplates`. Scale the workload to zero (a controller recreates any Pod you delete), edit the PV (or delete the PVC and PV and apply them again, first removing `spec.claimRef.uid` and `spec.claimRef.resourceVersion` from the PV so the PVC binds), then scale it back up.

If a PV's `mountOptions` change while its Pods run, the running Pods keep working with the old options, because the PV's Mountpoint on each node keeps the options it started with. On a node where that Mountpoint still runs, a new Pod of the PV fails to mount, with a `FailedMount` event that says `mount options mismatch`, until every Pod using the old Mountpoint there has stopped. On other nodes, the new Pod mounts with the new options, so the PV runs with different options on different nodes. A rolling update can stall: a new Pod placed on a node where old Pods still run can't mount, and the controller keeps those old Pods until the new Pod is ready. To get every Pod onto the new options, scale every workload that uses the PV to zero, wait until their Pods are gone, then scale them back up.

### Process sharing

For how several workloads share one Mountpoint process, see [MOUNTPOINT_PROCESS_SHARING.md](MOUNTPOINT_PROCESS_SHARING.md).

## Other features

- Metrics: see [METRICS.md](METRICS.md).

## Troubleshooting

See [TROUBLESHOOTING.md](TROUBLESHOOTING.md).
