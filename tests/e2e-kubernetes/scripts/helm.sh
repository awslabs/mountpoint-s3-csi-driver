#!/usr/bin/env bash

set -euox pipefail

function helm_uninstall_driver() {
  HELM_BIN=${1}
  KUBECTL_BIN=${2}
  RELEASE_NAME=${3}
  KUBECONFIG=${4}
  CLUSTER_TYPE=${5}

  if release_exists ${HELM_BIN} ${RELEASE_NAME} ${KUBECONFIG}; then
    if [[ "${CLUSTER_TYPE}" == "openshift" ]]; then
      echo "OpenShift cluster detected - using graceful Helm uninstall as ClusterRoleBindings and ServiceAccounts cannot be deleted due to admission webhooks."
      set +e
      $HELM_BIN uninstall $RELEASE_NAME --namespace kube-system --kubeconfig $KUBECONFIG --debug
      set -e
      $KUBECTL_BIN delete secret --namespace kube-system -l "owner=helm,name=${RELEASE_NAME}" --ignore-not-found --kubeconfig "$KUBECONFIG"
    else
      $HELM_BIN uninstall $RELEASE_NAME --namespace kube-system --kubeconfig $KUBECONFIG
    fi

    $KUBECTL_BIN wait --for=delete pod --selector="app=s3-csi-node" -n kube-system --timeout=60s --kubeconfig $KUBECONFIG
  else
    echo "driver does not seem to be installed"
  fi
  # A cancelled credentials test can leave aws-secret behind, and the CSI node would use its test credentials.
  $KUBECTL_BIN delete secret aws-secret -n kube-system --ignore-not-found --timeout=60s --kubeconfig "$KUBECONFIG"
  # Clean up the mount-s3 namespace before reinstalling. A previous run may
  # have left Mountpoint pods in mount-s3 that are still running, and
  # Kubernetes rejects new resource creation in a namespace that is being terminated.
  if $KUBECTL_BIN get namespace mount-s3 --kubeconfig $KUBECONFIG &>/dev/null; then
    echo "Deleting leftover mount-s3 namespace..."
    # Mountpoint pods ignore SIGTERM and have a 10-minute termination grace period - bypass it.
    $KUBECTL_BIN delete pods --all --namespace mount-s3 --grace-period=0 --force --ignore-not-found --kubeconfig $KUBECONFIG || true
    $KUBECTL_BIN delete namespace mount-s3 --kubeconfig $KUBECONFIG --ignore-not-found --wait=false
    if ! $KUBECTL_BIN wait --for=delete namespace/mount-s3 --timeout=120s --kubeconfig $KUBECONFIG; then
      echo "WARNING: mount-s3 namespace did not finish terminating within 120s"
      $KUBECTL_BIN get namespace mount-s3 -o yaml --kubeconfig $KUBECONFIG || true
    fi
  fi
  $KUBECTL_BIN get pods -A --kubeconfig $KUBECONFIG
  $KUBECTL_BIN get CSIDriver --kubeconfig $KUBECONFIG
}

function helm_install_driver() {
  HELM_BIN=${1}
  KUBECTL_BIN=${2}
  RELEASE_NAME=${3}
  REPOSITORY=${4}
  TAG=${5}
  KUBECONFIG=${6}
  CSI_DRIVER_IRSA_ROLE_ARN=${7}
  CLUSTER_TYPE=${8}

  helm_uninstall_driver \
    "$HELM_BIN" \
    "$KUBECTL_BIN" \
    "$RELEASE_NAME" \
    "$KUBECONFIG" \
    "$CLUSTER_TYPE"

  if [[ -n "${CSI_DRIVER_IRSA_ROLE_ARN}" ]]; then
    echo "Configuring IRSA for CSI driver with role: ${CSI_DRIVER_IRSA_ROLE_ARN}"
    IRSA_FLAG="--set node.serviceAccount.annotations.eks\\.amazonaws\\.com/role-arn=${CSI_DRIVER_IRSA_ROLE_ARN}"
  else
    echo "Using instance profile for CSI driver"
    IRSA_FLAG=""
  fi

  $HELM_BIN upgrade --install $RELEASE_NAME --namespace kube-system ./charts/aws-mountpoint-s3-csi-driver --values \
    ./charts/aws-mountpoint-s3-csi-driver/values.yaml \
    --set unsupportedDevInstall=true \
    --set image.repository=${REPOSITORY} \
    --set image.tag=${TAG} \
    --set image.pullPolicy=Always \
    --set node.serviceAccount.create=true \
    ${IRSA_FLAG} \
    --kubeconfig ${KUBECONFIG}
  # First, as on clusters provisioning nodes on demand (e.g. EKS Auto Mode), the daemonsets' pods only appear
  # once a node gets provisioned for the controller.
  # The chart deploys the controller only with supportLegacyPodMounts or experimental.reserveHeadroomForMountpointPods.
  if $KUBECTL_BIN get deployment s3-csi-controller -n kube-system --kubeconfig $KUBECONFIG >/dev/null 2>&1; then
    $KUBECTL_BIN rollout status deployment s3-csi-controller -n kube-system --timeout=5m --kubeconfig $KUBECONFIG
  fi
  $KUBECTL_BIN rollout status daemonset s3-csi-node -n kube-system --timeout=60s --kubeconfig $KUBECONFIG
  # Wait for pod readiness (rollout status doesn't support OnDelete strategy)
  $KUBECTL_BIN wait --for=condition=Ready pods -l app=s3-csi-mounter -n kube-system --timeout=60s --kubeconfig $KUBECONFIG
  $KUBECTL_BIN get pods -A --kubeconfig $KUBECONFIG
  echo "s3-csi-node-image: $($KUBECTL_BIN get daemonset s3-csi-node -n kube-system -o jsonpath="{$.spec.template.spec.containers[:1].image}" --kubeconfig $KUBECONFIG)"

  helm_validate_driver \
    "$HELM_BIN" \
    "$KUBECTL_BIN" \
    "$RELEASE_NAME" \
    "$KUBECONFIG"
}

function helm_validate_driver() {
  HELM_BIN=${1}
  KUBECTL_BIN=${2}
  RELEASE_NAME=${3}
  KUBECONFIG=${4}

  if ! driver_installed ${HELM_BIN} ${RELEASE_NAME} ${KUBECONFIG}; then
    echo "Driver $RELEASE_NAME must be installed"
    exit 1
  fi

  echo "Validating $RELEASE_NAME on the server side..."

  # Get all installed manifests and validate them on the server side
  $HELM_BIN get manifest --namespace kube-system --kubeconfig ${KUBECONFIG} $RELEASE_NAME | \
    $KUBECTL_BIN replace --kubeconfig $KUBECONFIG --dry-run=server --validate=strict --warnings-as-errors -f -
}

function driver_installed() {
  HELM_BIN=${1}
  RELEASE_NAME=${2}
  KUBECONFIG=${3}
  set +e
  if [[ $($HELM_BIN list -A --kubeconfig $KUBECONFIG | grep $RELEASE_NAME) == *deployed* ]]; then
    set -e
    return 0
  else
    set -e
    return 1
  fi
}

function release_exists() {
  HELM_BIN=${1}
  RELEASE_NAME=${2}
  KUBECONFIG=${3}
  set +e
  if $HELM_BIN status "$RELEASE_NAME" --namespace kube-system --kubeconfig "$KUBECONFIG" >/dev/null 2>&1; then
    set -e
    return 0
  else
    set -e
    return 1
  fi
}
