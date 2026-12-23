# Local cache on an NVMe instance store

These steps add an NVMe node to `mp-dev-cluster`, put the Mountpoint Runner cache on its instance-store disk, and run the cache e2e tests. While `values.yaml` is deployed, the driver runs only on the NVMe node, which breaks S3 mounts on other nodes. See [CACHING.md](../../docs/CACHING.md#using-local-volume-static-provisioner-to-use-local-nvme) for the customer setup.

Run the commands from the repository root, with `kubectl` on `mp-dev-cluster`.

## Which to pick

Both offer the disk as StorageClass `nvme-ssd` on nodes labelled `s3.csi.aws.com/local-nvme=true`, so steps 2 to 4 are the same.

- [Local Volume Static Provisioner](local-volume-static-provisioner/): what CACHING.md documents for customers; pick it to match that setup.
- [EC2 instance store CSI driver](https://docs.aws.amazon.com/eks/latest/userguide/lis-csi.html): an EKS add-on that provisions the disk on demand, set up in [instance-store-csi/](instance-store-csi/), with nothing to apply by hand. It does not support m5d, so its node is an m8id.large.

Run step 5 for one before setting up the other: both create StorageClass `nvme-ssd`.

## 1. Add an NVMe node

With the Local Volume Static Provisioner:

```bash
eksctl create nodegroup -f dev/nvme/local-volume-static-provisioner/nodegroup.yaml
kubectl apply -f dev/nvme/local-volume-static-provisioner/local-static-provisioner.yaml
until kubectl get pv | grep nvme-ssd; do sleep 5; done
```

If no PV appears, see `kubectl -n kube-system logs ds/local-static-provisioner`.

Or with the EC2 instance store CSI driver:

```bash
eksctl create nodegroup -f dev/nvme/instance-store-csi/cluster.yaml
eksctl create addon -f dev/nvme/instance-store-csi/cluster.yaml
kubectl get storageclass nvme-ssd
```

## 2. Deploy the driver

```bash
./dev/mp-dev.sh deploy
helm upgrade aws-mountpoint-s3-csi-driver ./charts/aws-mountpoint-s3-csi-driver --namespace kube-system \
    --reuse-values --values dev/nvme/values.yaml
kubectl -n kube-system delete pod -l app=s3-csi-mountpoint-runner
```

## 3. Mount a cached PV

Set `bucketName` and the region in `cache-example.yaml`, then:

```bash
kubectl apply -f dev/nvme/cache-example.yaml
kubectl wait --for=condition=Ready pod/s3-nvme-cache-app --timeout=5m
kubectl -n kube-system get pvc -l s3.csi.aws.com/type=local-ephemeral-cache
RUNNER=$(kubectl -n kube-system get pod -l app=s3-csi-mountpoint-runner -o jsonpath='{.items[0].metadata.name}')
kubectl -n kube-system logs "$RUNNER" | grep cache.limitStrategy
kubectl -n kube-system exec "$RUNNER" -- ls -ln /cache
```

The PVC is `Bound` (to a `local-pv-*` with the Local Volume Static Provisioner), and `/cache` holds one directory for the mount.

## 4. Run the cache e2e tests

```bash
kubectl delete -f dev/nvme/cache-example.yaml
(cd tests/e2e-kubernetes && KUBECONFIG=~/.kube/config go test -ginkgo.vv -timeout 90m -ginkgo.focus='daemonset-cache' \
    --bucket-region=eu-north-1 --cluster-name=mp-dev-cluster)
```

Use `-ginkgo.focus='daemonset-cache.*NVMe instance store'` for the NVMe case only. If a run is killed, repeat step 2 before the next one, and delete any `s3-csi-k8s-e2e-*` buckets it left.

## 5. Clean up

With the Local Volume Static Provisioner:

```bash
kubectl delete -f dev/nvme/cache-example.yaml --ignore-not-found
./dev/mp-dev.sh deploy-helm-chart
kubectl delete -f dev/nvme/local-volume-static-provisioner/local-static-provisioner.yaml
eksctl delete nodegroup -f dev/nvme/local-volume-static-provisioner/nodegroup.yaml --approve
# The provisioner leaves the PVs of removed nodes behind.
kubectl get pv -o jsonpath='{range .items[?(@.spec.storageClassName=="nvme-ssd")]}{.metadata.name} {.spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].values[0]}{"\n"}{end}' |
    while read -r pv node; do kubectl get node "$node" >/dev/null 2>&1 || kubectl delete pv "$pv"; done
```

Or with the EC2 instance store CSI driver, whose PVs are deleted only while its plugin runs:

```bash
kubectl delete -f dev/nvme/cache-example.yaml --ignore-not-found
./dev/mp-dev.sh deploy-helm-chart
while kubectl get pv | grep -q nvme-ssd; do sleep 5; done
eksctl delete addon --cluster mp-dev-cluster --region eu-north-1 --name aws-ec2-local-instance-store-csi-driver
eksctl delete nodegroup -f dev/nvme/instance-store-csi/cluster.yaml --approve --wait
```
