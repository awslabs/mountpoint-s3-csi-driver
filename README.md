# Mountpoint for Amazon S3 CSI Driver

> [!NOTE]
> This is the documentation for **v3** of the Mountpoint for Amazon S3 CSI Driver. Each earlier major version keeps its documentation on its own branch:
>
> | Major version | Where Mountpoint runs | Documentation |
> |---|---|---|
> | v3 | A Mountpoint Runner Pod on each node, which runs every Mountpoint process on that node | This branch |
> | v2 | A Mountpoint Pod for each volume | [`v2` branch](https://github.com/awslabs/mountpoint-s3-csi-driver/tree/v2) |
> | v1 | A systemd service on the host | [`v1` branch](https://github.com/awslabs/mountpoint-s3-csi-driver/tree/v1) |
>
> To find the version you run, check the image tag of the CSI node, `kubectl get daemonset s3-csi-node -n kube-system -o jsonpath='{.spec.template.spec.containers[0].image}'`, or the add-on version in the Amazon EKS console. To move to v3, see [Upgrading to v3](docs/UPGRADING_TO_V3.md).

## Overview
The Mountpoint for Amazon S3 Container Storage Interface (CSI) Driver allows your Kubernetes applications to access Amazon S3 objects through a file system interface. Built on [Mountpoint for Amazon S3](https://github.com/awslabs/mountpoint-s3), the Mountpoint CSI driver presents an Amazon S3 bucket as a storage volume accessible by containers in your Kubernetes cluster. The Mountpoint CSI driver implements the [CSI](https://github.com/container-storage-interface/spec/blob/master/spec.md) specification for container orchestrators (CO) to manage storage volumes.

For Amazon EKS clusters, the Mountpoint for Amazon S3 CSI driver is also available as an [EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/eks-add-ons.html) to provide automatic installation and management.

## Features
* **Static Provisioning** - Associate an existing S3 bucket with a [PersistentVolume](https://kubernetes.io/docs/concepts/storage/persistent-volumes/) (PV) for consumption within Kubernetes.
* **Mount Options** - Mount options can be specified in the PersistentVolume (PV) resource to define how the volume should be mounted. For Mountpoint-specific options, take a look at the [Mountpoint docs for configuration](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md).
* **Mountpoint Process Sharing** - Pods on the same node that use the same volume share a single Mountpoint process when appropriate, improving resource utilization. See [Mountpoint Process Sharing](docs/MOUNTPOINT_PROCESS_SHARING.md) for more details.
* **Managed Local Cache** - Give each node an [emptyDir](https://kubernetes.io/docs/concepts/storage/volumes/#emptydir) or a [generic ephemeral volume](https://kubernetes.io/docs/concepts/storage/ephemeral-volumes/#generic-ephemeral-volumes) as a local cache, set in the driver's Helm values, and turn it on for each PersistentVolume that should use it. See [Caching Configuration](docs/CACHING.md) for more details.

Mountpoint for Amazon S3 does not implement all the features of a POSIX file system, and there are some differences that may affect compatibility with your application. See [Mountpoint file system behavior](https://github.com/awslabs/mountpoint-s3/blob/main/doc/SEMANTICS.md) for a detailed description of Mountpoint's behavior and POSIX support and how they could affect your application.

## Installation

The S3 CSI Driver is distributed through the following supported channels:
- **EKS Addon** (recommended for EKS clusters) — see [Amazon EKS guide](https://docs.aws.amazon.com/eks/latest/userguide/s3-csi.html)
- **Helm repository** — `helm repo add aws-mountpoint-s3-csi-driver https://awslabs.github.io/mountpoint-s3-csi-driver`

> [!WARNING]
> Installing directly from a GitHub branch (`main`, `release-X.Y`, or any other) is not supported. Charts in the GitHub repository may reference unreleased images or contain in-progress changes that are incompatible with published binaries. Please migrate to the Helm repository or EKS Addon installation methods.

See [Driver Installation](docs/INSTALL.md) for detailed instructions.

## Container Images
| Driver Version | [ECR Public](https://gallery.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver) Image |
|----------------|---------------------------------------------------------------------------------------------------|
| v2.10.0        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.10.0                      |

<details>
<summary>Previous Images</summary>

| Driver Version | [ECR Public](https://gallery.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver) Image |
|----------------|---------------------------------------------------------------------------------------------------|
| v2.9.2         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.9.2                       |
| v2.9.1         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.9.1                       |
| v2.9.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.9.0                       |
| v2.8.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.8.0                       |
| v2.7.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.7.0                       |
| v2.6.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.6.0                       |
| v2.5.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.5.0                       |
| v2.4.1         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.4.1                       |
| v2.4.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.4.0                       |
| v2.3.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.3.0                       |
| v2.2.2         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.2.2                       |
| v2.2.1         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.2.1                       |
| v2.2.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.2.0                       |
| v2.1.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.1.0                       |
| v2.0.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v2.0.0                       |
| v1.15.0        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.15.0                      |
| v1.14.1        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.14.1                      |
| v1.14.0        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.14.0                      |
| v1.13.0        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.13.0                      |
| v1.12.0        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.12.0                      |
| v1.11.0        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.11.0                      |
| v1.10.0        | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.10.0                      |
| v1.9.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.9.0                       |
| v1.8.1         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.8.1                       |
| v1.8.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.8.0                       |
| v1.7.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.7.0                       |
| v1.6.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.6.0                       |
| v1.5.1         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.5.1                       |
| v1.4.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.4.0                       |
| v1.3.1         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.3.1                       |
| v1.3.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.3.0                       |
| v1.2.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.2.0                       |
| v1.1.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.1.0                       |
| v1.0.0         | public.ecr.aws/mountpoint-s3-csi-driver/aws-mountpoint-s3-csi-driver:v1.0.0                       |
</details>

## Releases

The Mountpoint for S3 CSI Driver follows [semantic versioning](https://semver.org/). The version will be bumped following the rules below:

* Significant breaking changes will be released as a `MAJOR` update.
* New features will be released as a `MINOR` update.
* Bug or vulnerability fixes will be released as a `PATCH` update.

Monthly releases will contain at minimum a `MINOR` version bump, even if the content would normally be treated as a `PATCH` version.

### Unstable Releases

Unstable versions (i.e., `beta`, `alpha`, or `rc`) are for testing purposes only and should not be used in production environments or with valuable data. The security and correctness of these releases are not guaranteed. Use unstable versions at your own risk.

## Support

Support will be provided for the latest version, and we may backport bug fixes or vulnerabilities to it as well as the previous major version.

This policy is non-binding and subject to change.

## Compatibility

The Mountpoint for S3 CSI Driver is compatible with Kubernetes versions v1.32+ and implements the CSI Specification v1.9.0. The driver supports **x86-64** and **arm64** architectures.

## Distros Support Matrix

The following table provides the support status for various distros with regards to CSI Driver version:

| Distro               | Stable     | Removed | Currently Supported EKS Versions |
|----------------------|-----------:|--------:|----------------------------------|
| Amazon Linux 2       |      1.0.0 |   2.8.0 | —                                |
| Amazon Linux 2023    |      1.0.0 |       — | 1.32 – 1.37                      |
| Ubuntu 20.04         |      1.0.0 |   2.5.0 | —                                |
| Ubuntu 22.04         |      1.0.0 |   2.8.0 | —                                |
| Ubuntu 24.04         |      2.0.0 |       — | 1.32 – 1.37                      |
| Ubuntu 26.04         |     2.10.0 |       — | 1.35 – 1.37                      |
| Bottlerocket >1.19.2 |      1.4.0 |       — | 1.32 – 1.37                      |

## Documentation

* [Driver Installation](docs/INSTALL.md)
* [Configuring volumes and credentials](docs/CONFIGURATION.md)
* [Configuring the Mountpoint Runner: volumes per node, memory and CPU](docs/MOUNTPOINT_RUNNER_CONFIG.md)
* [Node autoscaling (Karpenter, Cluster Autoscaler)](docs/AUTOSCALING.md)
* [Troubleshooting](docs/TROUBLESHOOTING.md)
* [Kubernetes Static Provisioning Example](/examples/kubernetes/static_provisioning)
* [Driver Uninstallation](docs/INSTALL.md#uninstalling-mountpoint-for-amazon-s3-csi-driver)
* [Development and Contributing](CONTRIBUTING.md)

## Contributing

We welcome contributions to the Mountpoint for Amazon S3 CSI driver! Please see [CONTRIBUTING.md](CONTRIBUTING.md) for more information on how to report bugs or submit pull requests.

## Security

If you discover a potential security issue in this project we ask that you notify AWS Security via our [vulnerability reporting page](http://aws.amazon.com/security/vulnerability-reporting/). Please do **not** create a public GitHub issue.

## Code of conduct

This project has adopted the [Amazon Open Source Code of Conduct](https://aws.github.io/code-of-conduct). See [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) for more details.

## License

This project is licensed under the Apache-2.0 License. It builds on a number of other awesome projects with open source licenses, and licenses for other projects can be found under the following locations in the CSI Driver's container image:

- Linux packages under `/usr/share/licenses/*`
- The CSI Driver's Go dependencies under `/LICENSES/*` (starting from v1.15.0)
- Mountpoint's Rust dependencies under `/mountpoint-s3/THIRD_PARTY_LICENSES`
