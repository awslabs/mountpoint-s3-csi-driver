# Unreleased

# v1.17.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.17.0/README.md)

### Notable changes
* Support Mountpoint [version 1.26.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.26.0) ([#1170](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1170))
  * Mountpoint is now built and packaged on AL2023, but still uses glibc 2.17. ([#2045](https://github.com/awslabs/mountpoint-s3/pull/2045))
  * Fix the file state after a failed upload. With `--incremental-upload`, a failed `fsync`, or a failed `close` from another process, left the file unusable: later opens, reads, appends and deletes failed. When an upload deferred by a `close` from another process failed, the next `open` failed too, while the writer's `close` reported success. The `open` now sees the file as it was last uploaded. The writer's `close` reports the error. A failed upload of a file in a new directory no longer makes the directory disappear. ([#2071](https://github.com/awslabs/mountpoint-s3/pull/2071))
  * Renaming or deleting a file whose upload was deferred by a `close` from another process, or renaming another file onto it, now completes the upload first instead of failing. ([#2071](https://github.com/awslabs/mountpoint-s3/pull/2071))
  * Reduce the number of threads and file descriptors Mountpoint uses on instances with more than 192 vCPUs. In our testing, this also lowered Mountpoint's CPU usage while maintaining or slightly improving throughput. ([#2083](https://github.com/awslabs/mountpoint-s3/pull/2083))
  * Fix Mountpoint switching to a different AWS credentials source when the one it is using fails. ([#2049](https://github.com/awslabs/mountpoint-s3/pull/2049))
  * Fix the local disk cache (`--cache`) exceeding `--max-cache-size`, or leaving less than 5% of its file system free without `--max-cache-size`, by up to one block per cache write in progress. ([#2041](https://github.com/awslabs/mountpoint-s3/pull/2041))
  * Fix renaming files in directory buckets when the object key of the file, which includes its directories and the `--prefix`, has non-ASCII characters, a newline, a `%` followed by two hexadecimal digits or a space at the start or end. Such renames failed or renamed another file. For example, renaming `a%41b.txt` renamed `aAb.txt` if that file existed. Otherwise the rename failed with "No such file or directory". ([#2077](https://github.com/awslabs/mountpoint-s3/pull/2077))
  * Update the internal S3 client to use the latest release of the AWS Common Runtime (CRT) libraries. ([#2049](https://github.com/awslabs/mountpoint-s3/pull/2049), [#2087](https://github.com/awslabs/mountpoint-s3/pull/2087))
* Add `node.updateStrategy` to set the update strategy of the node DaemonSet. ([#1162](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1162))
* For pod-level credentials, point `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` at `/dev/null` instead of paths that don't exist. ([#1146](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1146))
* Drop support for Kubernetes 1.31. The Helm chart now requires Kubernetes 1.32 or later. ([#1107](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1107))

# v1.16.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.16.0/README.md)

### Notable changes
* Support Mountpoint [version 1.25.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.25.0)
  * Amazon Linux 2 reached end of support on June 30, 2026, and Mountpoint is no longer tested on it (1.25.0, [#2033](https://github.com/awslabs/mountpoint-s3/pull/2033)). The `mount-s3` bundled with the CSI Driver still runs on Amazon Linux 2 hosts.
  * Breaking change (1.25.0): Mountpoint fails to start when `AWS_MAX_ATTEMPTS`, set with the `aws-max-attempts` mount option, is not a positive integer. Previously `0` selected 4 attempts and other invalid values were silently ignored. `aws-max-attempts 1` no longer retries failed S3 requests, and values above 64 no longer prevent Mountpoint from starting. ([#1996](https://github.com/awslabs/mountpoint-s3/pull/1996), [#2010](https://github.com/awslabs/mountpoint-s3/pull/2010))
  * Mountpoint detects the EC2 instance type from the instance's DMI tables before querying IMDS (1.25.0). Where IMDS is disabled or unreachable, the default target throughput now matches the instance's network bandwidth instead of falling back to 10 Gbps. This can increase memory and network usage; use the `maximum-throughput-gbps 10` mount option to keep the previous target. ([#2006](https://github.com/awslabs/mountpoint-s3/pull/2006))
  * Breaking change (1.22.0): Opening a new file handle after close now succeeds and triggers completion of a deferred upload if required; duplicate references to the closed file handle become invalid. See SEMANTICS.md#close-and-re-open. ([mountpoint-s3#1704](https://github.com/awslabs/mountpoint-s3/pull/1704))
  * Breaking change (1.24.0): Mountpoint limits how many files can be open for writing at the same time, derived from `--memory-target` and `--write-part-size`; beyond the limit `open()` for write fails with `ENOMEM`. See CONFIGURATION.md#maximum-number-of-files-open-for-writing. ([mountpoint-s3#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * Add `--memory-target` to set a target for total memory usage (1.24.0). Mountpoint now fails at startup if `--read-part-size` exceeds the memory available for data buffers and `--memory-target` was set explicitly; with the default target the read part size is reduced with a warning. ([mountpoint-s3#1936](https://github.com/awslabs/mountpoint-s3/pull/1936))
  * The default memory target now respects cgroup memory limits (1.23.0, [#1806](https://github.com/awslabs/mountpoint-s3/pull/1806)), including limits inherited from parent slices (1.24.0, [#1933](https://github.com/awslabs/mountpoint-s3/pull/1933)).
  * Adopt a unified memory pool to reduce overall memory usage (1.20.0, [#1511](https://github.com/awslabs/mountpoint-s3/pull/1511)).
  * Change default logging level from WARN to INFO (1.21.0, [#1605](https://github.com/awslabs/mountpoint-s3/pull/1605), [#1668](https://github.com/awslabs/mountpoint-s3/pull/1668)). Log lines now include the thread ID (1.20.0, [#1460](https://github.com/awslabs/mountpoint-s3/pull/1460)); FUSE/S3 request metric names and format changed (1.21.0, [#1630](https://github.com/awslabs/mountpoint-s3/pull/1630), [#1653](https://github.com/awslabs/mountpoint-s3/pull/1653), [#1677](https://github.com/awslabs/mountpoint-s3/pull/1677)); cache metrics changed (1.22.0, [#1716](https://github.com/awslabs/mountpoint-s3/pull/1716), [#1721](https://github.com/awslabs/mountpoint-s3/pull/1721), [#1738](https://github.com/awslabs/mountpoint-s3/pull/1738)); memory pool metrics renamed (`pool.reserved_bytes` -> `pool.acquired_bytes`/`pool.bytes_in_use`, `size` dimension -> `buffer_size`) (1.24.0, [#1936](https://github.com/awslabs/mountpoint-s3/pull/1936)).
  * Add OTLP metrics export via `--otlp-endpoint` (1.21.0, [#1685](https://github.com/awslabs/mountpoint-s3/pull/1685)).
  * Add `--infer-content-type` (1.23.0, [#1790](https://github.com/awslabs/mountpoint-s3/pull/1790)) and `crc64nvme` for `--upload-checksums` (1.23.0, [#1838](https://github.com/awslabs/mountpoint-s3/pull/1838)).
  * Support `NO_PROXY` (1.20.0, [#1520](https://github.com/awslabs/mountpoint-s3/pull/1520)).
  * Fixes: incremental upload with very large write part sizes ([#1538](https://github.com/awslabs/mountpoint-s3/pull/1538)), panic on unlink race ([#1596](https://github.com/awslabs/mountpoint-s3/pull/1596)), "file does not exist" during concurrent listing ([#1648](https://github.com/awslabs/mountpoint-s3/pull/1648)), I/O errors after closing a truncated file ([#1781](https://github.com/awslabs/mountpoint-s3/pull/1781)), default data cache limit validation ([#1779](https://github.com/awslabs/mountpoint-s3/pull/1779)), STS Web Identity with source profile ([#1889](https://github.com/awslabs/mountpoint-s3/pull/1889)); reduced append-upload memory ([#1882](https://github.com/awslabs/mountpoint-s3/pull/1882)); CRT updates ([#1778](https://github.com/awslabs/mountpoint-s3/pull/1778), [#1819](https://github.com/awslabs/mountpoint-s3/pull/1819)).
  * Fixes (1.25.0): new files reported as missing with negative metadata caching ([#1985](https://github.com/awslabs/mountpoint-s3/pull/1985)), directories appearing as missing and listings ending early on empty S3 listing pages ([#1954](https://github.com/awslabs/mountpoint-s3/pull/1954), [#2023](https://github.com/awslabs/mountpoint-s3/pull/2023)), a file system hang on concurrent forget and rename or listing ([#1995](https://github.com/awslabs/mountpoint-s3/pull/1995)), `incremental-upload` not detecting concurrent writes when appending at offset 0 ([#1970](https://github.com/awslabs/mountpoint-s3/pull/1970)).
* Ignore `aws-max-attempts` mount option values that are not positive integers, and log a warning. Mountpoint fails to start with them since v1.25.0; with the value ignored, it uses its default number of attempts, as before.
* Add support for Kubernetes 1.37. ([#1055](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1055))
* Add support for Ubuntu 24.04, and Ubuntu 26.04 on Kubernetes 1.35+. ([#1046](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1046), [#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053), [#1056](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1056))
* Drop support for Kubernetes 1.25 to 1.30. The Helm chart now requires Kubernetes 1.31 or later. ([#775](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/775), [#874](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/874))
* Deprecate Amazon Linux 2, Ubuntu 20.04 and Ubuntu 22.04. ([#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053))
* Update container base image from Amazon Linux 2 to Amazon Linux 2023. ([#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053))
* Migrate CSI sidecar images in Helm chart values to `public.ecr.aws/csi-components` registry, and update sidecar images to csi-node-driver-registrar:v2.18.0-eksbuild.6 and livenessprobe:v2.20.0-eksbuild.6. ([#1053](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1053), [#1079](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1079))
* Update Go to 1.27.4 and Go dependencies with known vulnerabilities. ([#1045](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1045), [#1079](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/1079))

# v1.15.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.15.0/README.md)

### Notable changes
* Support Mountpoint [version 1.19.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.19.0)
  * Mountpoint for Amazon S3 adds support for renaming files using the RenameObject API when mounting directory buckets in S3 Express One Zone. ([mountpoint-s3#1468](https://github.com/awslabs/mountpoint-s3/pull/1468))
* Re-create dbus connection to systemd when connection is lost. ([#512](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/512))

# v1.14.1

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.14.1/README.md)

### Notable changes
* Support Mountpoint [version 1.16.2](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.16.2)
  * Address an issue introduced in v1.16.0 (with CSI Driver v1.14.0) that could affect throughput and memory usage in workloads with many concurrent random read operations. ([mountpoint-s3#1355](https://github.com/awslabs/mountpoint-s3/pull/1355))

# v1.14.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.14.0/README.md)

### Notable changes
* Support Mountpoint [version 1.16.1](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.16.1)
  * __Breaking change:__ The logging target used by a significant amount of Mountpoint code has changed. Some logs originally written under the `mountpoint_s3` target are now written under `mountpoint_s3_fs`. You may need to update any code configuring or filtering logging. ([mountpoint-s3#1304](https://github.com/awslabs/mountpoint-s3/pull/1304))
  * Mountpoint for Amazon S3 adds support for S3 Access Points for directory buckets in AWS Dedicated Local Zones. ([aws-c-s3#502](https://github.com/awslabs/aws-c-s3/pull/502))
  * Address an issue in GetObject requests that could result in read operations to fail. ([mountpoint-s3#1334](https://github.com/awslabs/mountpoint-s3/pull/1334))
* Ensure `util.ReplaceFile` is safe to call concurrently ([#421](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/421)) (Fixes [#418](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/418))

# v1.13.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.13.0/README.md)

### Notable changes
* Add a more robust check for corrupted mounts ([#401](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/401))
* Support Mountpoint [version 1.15.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.15.0)
  * __Breaking change:__ CLI flags `--sse` and `--sse-kms-key-id` are now applied to object uploads to the xz cache. ([mountpoint-s3#1257](https://github.com/awslabs/mountpoint-s3/pull/1257))
  * Add a new command-line argument `--negative-metadata-ttl` to independently set the time-to-live (TTL) for cached negative entries. ([mountpoint-s3#1246](https://github.com/awslabs/mountpoint-s3/pull/1246))
  * Add support for appending to objects originally uploaded with a CRC64-NVME checksum. ([mountpoint-s3#1235](https://github.com/awslabs/mountpoint-s3/pull/1235))

# v1.12.0

[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/main/README.md)

### Notable changes
* Add `HostToContainer` mount propagation, replacing the previous method of reading mount points via `/host/proc/mounts`. ([#321](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/321))
* Support Mountpoint [version 1.14.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.14.0)
  * Fix an issue where an interrupt during readdir syscall leads to an error. ([mountpoint-s3#965](https://github.com/awslabs/mountpoint-s3/pull/965))
  * Fix an issue where the source bucket of a shared cache block was not correctly validated. ([mountpoint-s3#1208](https://github.com/awslabs/mountpoint-s3/pull/1208))

# v1.11.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.11.0/README.md)

### Notable changes
* Support Mountpoint [version 1.13.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.13.0)
  * Mountpoint now supports AWS Dedicated Local Zones. ([awslabs/aws-c-s3#465](https://github.com/awslabs/aws-c-s3/pull/465))
  * Mountpoint now offers a new command-line flag `--incremental-upload`, available when mounting directory buckets in S3 Express One Zone.
    When set, Mountpoint will perform all uploads incrementally and support appending to existing objects. ([mountpoint-s3#1165](https://github.com/awslabs/mountpoint-s3/pull/1165))
  * Mountpoint now offers a new command-line argument `--cache-xz <BUCKET>` which enables caching of object content to the specified bucket on S3 Express One Zone.
    To get started, see the [shared cache section of the configuration documentation](https://github.com/awslabs/mountpoint-s3/blob/main/doc/CONFIGURATION.md#shared-cache).
    ([mountpoint-s3#1145](https://github.com/awslabs/mountpoint-s3/pull/1145))
  * Mountpoint now implements statfs to report non-zero synthetic values.
    This may unblock applications which rely on verifying there is available space before creating new files. ([mountpoint-s3#1118](https://github.com/awslabs/mountpoint-s3/pull/1118))

# v1.10.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.10.0/README.md)

### Notable changes
* Support Mountpoint version 1.10.0, including adaptive prefetching for better memory utilization

# v1.9.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.9.0/README.md)

### Notable changes
* Add support for pod-level authentication in volumes ([#111](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/111))
  * See documentation for this feature in the [configuration documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/main/docs/CONFIGURATION.md)
* Support Mountpoint [version 1.9.1](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.9.1)
  * Add AWS ISO partitions to STS credential provider, resolving IRSA authentication issues. ([awslabs/aws-c-auth#253](https://github.com/awslabs/aws-c-auth/pull/253))
  * Mountpoint now offers multi-nic configuration. See the Mountpoint documentation for details.
  * Customers may experience improvements in bandwidth usage when reading multiple files concurrently and reduced memory consumption.


# v1.8.1
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.8.1/README.md)

### Notable changes
* Pass long-term AWS credentials via file ([#252](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/252))

# v1.8.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.8.0/README.md)

### Notable changes
* Support Mountpoint [version 1.8.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.8.0),
  * Mountpoint now offers two new command-line arguments `--read-part-size <SIZE>` and `--write-part-size <SIZE>` which allow to specify different part sizes to be used when reading and writing respectively. ([mountpoint-s3#949](https://github.com/awslabs/mountpoint-s3/pull/949))
  * Fix issue where empty environment variables for STS web identity credentials could cause segmentation fault. ([mountpoint-s3#963](https://github.com/awslabs/mountpoint-s3/pull/963))
* Add retry to reading `/proc/mounts` ([#234](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/234))
* Add Kubernetes version to user-agent ([#224](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/224))

# v1.7.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.7.0/README.md)

### Notable changes
* Support Mountpoint [version 1.7.2](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.7.2), including the ability to configure the metadata cache independently of data caching, changes to default metadata TTLs when using `--cache` flag, the option to disable additional checksums for S3 implementations not supporting them, and other changes
* Support configuring `/proc/mounts` path ([#191](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/191))

# v1.6.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.6.0/README.md)

### Notable changes
* Support Mountpoint [version 1.6.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.6.0), including configurable retries and sse-kms support

# v1.5.1
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.5.0/README.md)

### Notable changes
* Support Mountpoint [version 1.5.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.5.0), including negative cahcing

# v1.4.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.4.0/README.md)

### Notable changes
* Support Bottlerocket OS ([#86](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/86))
* Support customizing tolerations ([#109](https://github.com/awslabs/mountpoint-s3-csi-driver/issues/109))

# v1.3.1
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.3.1/README.md)

### Notable changes
* Support Mountpoint [version 1.4.1](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.4.1) which is a patchfix for a critical bug

# v1.3.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.3.0/README.md)

### Notable changes
* Support Mountpoint [version 1.4.0](https://github.com/awslabs/mountpoint-s3/releases/tag/mountpoint-s3-1.4.0) which supports file overwrite ([#139](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/139))

# v1.2.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.2.0/README.md)

### Notable changes
* Support Mountpoint version 1.3.2 ([#121](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/121))
* Make helm charts more configurable ([#116](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/116))

# v1.1.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.1.0/README.md)

### Notable changes
* Support Mountpoint version 1.3.1 which supports S3 Express One Zone ([#90](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/90))

# v1.0.0
[Documentation](https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v1.0.0/README.md)

### Notable changes
* Initial release to support using [Mountpoint for Amazon S3](https://github.com/awslabs/mountpoint-s3) to mount S3 buckets as a persistent volume in your kubernetes cluster
    * Mountpoint Version: 1.1.1
* Add support for Static Provisioning ([#2](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/2), [#4](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/4))
* Add helm install  ([#8](https://github.com/awslabs/mountpoint-s3-csi-driver/pull/8))
