package custom_testsuites

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"

	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/repo"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/errors"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"
	"sigs.k8s.io/yaml"

	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
)

// Upgrade/Rollback Test Coverage Summary
//
// What's Covered:
// The tests verify IRSA authentication (both driver-level and pod-level) with credential refresh by running for 90 minutes
// to exceed the 1-hour IAM role session duration and 10-minute service account token expiration cycles, ensuring credentials
// work across version transitions. They also ensure workload continuity by creating pods before/after upgrade/rollback and
// monitoring that file operations (read/write/delete) continue working throughout both processes, with clean pod termination
// verified at each stage.
//
// What's NOT Covered:
// EKS Pod Identity authentication is NOT tested (only IRSA is tested). TODO: Add EKS Pod Identity test coverage.
// Caching configurations (emptyDir, ephemeral, shared cache) are completely untested, and Mountpoint Pod Sharing scenarios
// during upgrades are not verified. Cross-account bucket access, resource limits on Mountpoint containers, and advanced
// mount options (like --prefix, --read-only, --metadata-ttl) are also not tested.
//
// However, these gaps are acceptable for upgrade/rollback testing because these features (cache, resource limits,
// mount options) are static configurations set at pod creation time and are not modified or maintained by the driver
// during pod lifecycle or version transitions. The upgrade/rollback process only affects the driver's control plane
// (credential refresh, pod scheduling, mount/unmount operations), which is covered by testing IRSA authentication
// and workload continuity. EKS Pod Identity should be added in future test iterations.

// This value defines how long the upgrade and rollback tests should take.
//
// This needs to be at least more than 70 minutes because
//  1. We ask for service account tokens that valid for 10 min
//  2. Session duration of the IAM roles we assume is 1 hour
//
// So, to make sure we hit both of the cycles in the worst case, we want to run our upgrade and rollback tests for 70min+.
// Therefore we can be sure if the credentials are successfully refreshed after the upgrade and rollback.
const UPGRADE_TEST_DURATION_IN_MINUTES = 90
const ROLLBACK_TEST_DURATION_IN_MINUTES = 90

// Token expiration for service account tokens during tests (10 minutes)
const TEST_TOKEN_EXPIRATION_SECONDS = 600

const helmRepo = "https://awslabs.github.io/mountpoint-s3-csi-driver"
const helmChartSource = "../../charts/aws-mountpoint-s3-csi-driver"
const helmChartName = "aws-mountpoint-s3-csi-driver"
const helmReleaseName = "mountpoint-s3-csi-driver"
const helmReleaseNamespace = "kube-system"

var helmChartPreviousVersion = os.Getenv("MOUNTPOINT_CSI_DRIVER_PREVIOUS_VERSION")
var helmChartNewVersion = os.Getenv("MOUNTPOINT_CSI_DRIVER_NEW_VERSION")
var helmChartContainerRepository = os.Getenv("REPOSITORY")
var helmChartContainerTag = os.Getenv("TAG")

// sourceBuildVersion is the only version that means the chart and image built from the current commit. The source
// build is packaged with it.
const sourceBuildVersion = "0.0.0-source"

// sourceBuildMajorVersion is the major version of the source build (sourceBuildVersion), which is V3 on
// this branch. Chart.yaml can't tell us, since its version isn't bumped until release. Bump this when starting a new
// major version's development branch.
const sourceBuildMajorVersion = 3

// isSourceBuild reports whether chart version v is sourceBuildVersion.
func isSourceBuild(v string) bool {
	return v == sourceBuildVersion
}

// majorVersion returns the major version of chart version v, and false if v isn't a valid version: a released
// version, e.g. 2.9.2, or sourceBuildVersion. Any other version with the "source" pre-release, e.g. 3.1.0-source,
// isn't valid.
func majorVersion(v string) (uint64, bool) {
	if isSourceBuild(v) {
		return sourceBuildMajorVersion, true
	}
	version, err := semver.StrictNewVersion(v)
	if err != nil || version.Prerelease() == "source" {
		return 0, false
	}
	return version.Major(), true
}

// crossesMajorVersion reports whether upgrading from chart version from to chart version to changes the major version.
// Rolling the driver back to the previous major version then can't serve mounts created by the new one, so workloads
// created on the new version (Set D) can't survive the rollback and are terminated before it. On a same-major upgrade,
// Set D is kept through the rollback and monitored to verify existing workloads survive.
func crossesMajorVersion(from, to string) bool {
	fromMajor, okFrom := majorVersion(from)
	toMajor, okTo := majorVersion(to)
	return okFrom && okTo && fromMajor != toMajor
}

// isV2ToV3Upgrade reports whether upgrading from chart version from to chart version to goes from V2 (a Mountpoint Pod
// per volume) to V3 (the Mountpoint Runner DaemonSet). On top of the usual checks, the test then creates two workloads that are
// stuck on V2 when the driver is upgraded, and checks that V3 recovers both and cleans up after them:
//   - one whose V2 Mountpoint Pod can't be scheduled, so it's Pending at the upgrade, and
//   - one carrying V2's headroom scheduling gate, which the V2 controller leaves in place with headroom off. The
//     upgrade turns on experimental.reserveHeadroomForMountpointPods, so V3 removes it.
//
// It's always a major-version upgrade too.
func isV2ToV3Upgrade(from, to string) bool {
	fromMajor, okFrom := majorVersion(from)
	toMajor, okTo := majorVersion(to)
	return okFrom && okTo && fromMajor == 2 && toMajor >= 3
}

// isDaemonsetSkewUpgrade reports whether upgrading from chart version from to chart version to stays within one major
// version with the Mountpoint Runner DaemonSet, V3 or later. Its update strategy is OnDelete, so after the upgrade every
// Mountpoint Runner still runs the previous version under the new CSI node, and the test recycles one node's Mountpoint
// Runner to also run the previous CSI node on the new Mountpoint Runner after the rollback. A major-version upgrade isn't one: its rollback can't serve
// the new version's mounts.
func isDaemonsetSkewUpgrade(from, to string) bool {
	fromMajor, ok := majorVersion(from)
	return ok && fromMajor >= 3 && !crossesMajorVersion(from, to)
}

// v2UnschedulableMemoryRequest is a V2 Mountpoint Pod memory request no test node can fit, so the Pod stays Pending.
// V3 ignores the volume attribute that sets it.
const v2UnschedulableMemoryRequest = "1Ti"

// migrationCleanupTimeout bounds the wait for the V3 controller to delete a V2 Mountpoint Pod left Pending: one drain
// sweep drops it from its MountpointS3PodAttachment, and the next one deletes it, each sweep 2 minutes apart.
const migrationCleanupTimeout = 10 * time.Minute

// tokenExpirationPostRenderer patches CSIDriver and ServiceAccount to use shorter token expiration for tests
type tokenExpirationPostRenderer struct {
	expirationSeconds int64
}

func (r *tokenExpirationPostRenderer) Run(renderedManifests *bytes.Buffer) (*bytes.Buffer, error) {
	decoder := yamlutil.NewYAMLOrJSONDecoder(renderedManifests, 4096)
	var result bytes.Buffer

	// We parse each YAML object from Helm manifests, handling EOF and skipping empty objects
	for {
		var obj map[string]any
		if err := decoder.Decode(&obj); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}

		if obj == nil {
			continue
		}

		kind, _ := obj["kind"].(string)

		// Patch CSIDriver token expiration
		if kind == "CSIDriver" {
			spec := obj["spec"].(map[string]any)
			tokenRequests := spec["tokenRequests"].([]any)
			// Loop handles variable array length
			for i := range tokenRequests {
				tr := tokenRequests[i].(map[string]any)
				tr["expirationSeconds"] = r.expirationSeconds
			}
		}

		// Patch ServiceAccount token expiration annotation
		if kind == "ServiceAccount" {
			metadata := obj["metadata"].(map[string]any)
			if name, _ := metadata["name"].(string); name == "s3-csi-driver-sa" {
				annotations, ok := metadata["annotations"].(map[string]any)
				if !ok {
					annotations = make(map[string]any)
					metadata["annotations"] = annotations
				}
				annotations["eks.amazonaws.com/token-expiration"] = fmt.Sprintf("%d", r.expirationSeconds)
			}
		}

		// Re-encode the object
		data, err := yaml.Marshal(obj)
		if err != nil {
			return nil, err
		}
		result.WriteString("---\n")
		result.Write(data)
	}

	return &result, nil
}

type s3CSIUpgradeTestSuite struct {
	tsInfo storageframework.TestSuiteInfo
}

func InitS3CSIUpgradeTestSuite() storageframework.TestSuite {
	return &s3CSIUpgradeTestSuite{
		tsInfo: storageframework.TestSuiteInfo{
			Name: "upgrade",
			TestPatterns: []storageframework.TestPattern{
				storageframework.DefaultFsPreprovisionedPV,
			},
		},
	}
}

func (t *s3CSIUpgradeTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *s3CSIUpgradeTestSuite) SkipUnsupportedTests(_ storageframework.TestDriver, pattern storageframework.TestPattern) {
	if pattern.VolType != storageframework.PreprovisionedPV {
		e2eskipper.Skipf("Suite %q does not support %v", t.tsInfo.Name, pattern.VolType)
	}
}

func (t *s3CSIUpgradeTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {
	f := framework.NewFrameworkWithCustomTimeouts(NamespacePrefix+"upgrade", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityLevel = admissionapi.LevelBaseline

	type local struct {
		config *storageframework.PerTestConfig

		// A list of cleanup functions to be called after each test to clean resources created during the test.
		cleanup []func(context.Context) error
	}

	var l local
	var oidcProvider string

	deferCleanup := func(f func(context.Context) error) {
		l.cleanup = append(l.cleanup, f)
	}

	cleanup := func(ctx context.Context) {
		var errs []error
		slices.Reverse(l.cleanup) // clean items in reverse order similar to how `defer` works
		for _, f := range l.cleanup {
			errs = append(errs, f(ctx))
		}
		framework.ExpectNoError(errors.NewAggregate(errs), "while cleanup resource")
	}

	createPod := func(ctx context.Context, serviceAccount string, place placement) *v1.Pod {
		vol := createVolumeResourceWithMountOptions(ctx, l.config, pattern, []string{"debug", "debug-crt", "allow-delete"})
		deferCleanup(vol.CleanupResource)

		pod := e2epod.MakePod(f.Namespace.Name, nil, []*v1.PersistentVolumeClaim{vol.Pvc}, admissionapi.LevelBaseline, "")
		pod.Spec.ServiceAccountName = serviceAccount
		place.apply(pod)

		pod, err := createPod(ctx, f.ClientSet, f.Namespace.Name, pod)
		framework.ExpectNoError(err)
		deferCleanup(func(ctx context.Context) error { return e2epod.DeletePodWithWait(ctx, f.ClientSet, pod) })

		return pod
	}

	checkBasicFileOperations := func(ctx context.Context, pod *v1.Pod) {
		seed := time.Now().UTC().UnixNano()
		filename := fmt.Sprintf("test-%d.txt", seed)
		path := filepath.Join(e2epod.VolumeMountPath1, filename)
		testWriteSize := 1024 // 1KB

		checkWriteToPathSucceed(ctx, f, pod, path, testWriteSize, seed)
		checkReadFromPathSucceed(ctx, f, pod, path, testWriteSize, seed)
		checkListingPathWithEntries(ctx, f, pod, e2epod.VolumeMountPath1, []string{filename, "test.txt"})
		checkDeletingPathSucceed(ctx, f, pod, path)
		checkListingPathWithEntries(ctx, f, pod, e2epod.VolumeMountPath1, []string{"test.txt"})
	}

	updateCSIDriversServiceAccountRole := func(ctx context.Context, oidcProvider, policyName string) {
		By("Updating CSI Driver's Service Account Role for IRSA")
		sa := csiDriverServiceAccount(ctx, f)

		role, removeRole := createRole(ctx, f, assumeRoleWithWebIdentityPolicyDocument(ctx, oidcProvider, sa), policyName)
		deferCleanup(removeRole)

		sa, restoreServiceAccountRole := overrideServiceAccountRole(ctx, f, sa, *role.Arn)
		deferCleanup(restoreServiceAccountRole)

		waitUntilRoleIsAssumableWithWebIdentity(ctx, f, sa)

		// Trigger recreation of our pods to use the new IAM role
		killCSIDriverPods(ctx, f)
	}

	assignPolicyToServiceAccount := func(ctx context.Context, sa *v1.ServiceAccount, policyName string) *v1.ServiceAccount {
		role, removeRole := createRole(ctx, f, assumeRoleWithWebIdentityPolicyDocument(ctx, oidcProvider, sa), policyName)
		deferCleanup(removeRole)

		sa, _ = overrideServiceAccountRole(ctx, f, sa, *role.Arn)
		waitUntilRoleIsAssumableWithWebIdentity(ctx, f, sa)
		return sa
	}

	createServiceAccountWithPolicy := func(ctx context.Context, policyName string) *v1.ServiceAccount {
		sa, removeSA := createServiceAccount(ctx, f)
		deferCleanup(removeSA)

		return assignPolicyToServiceAccount(ctx, sa, policyName)
	}

	enablePLI := func(ctx context.Context) context.Context {
		return contextWithVolumeAttributes(ctx, map[string]string{"authenticationSource": "pod"})
	}

	// createTestWorkloads creates workloads with different access levels, placed by place.
	createTestWorkloads := func(ctx context.Context, pliFullAccessSA, pliReadOnlyAccessSA *v1.ServiceAccount, place placement) (fullAccessPods, readOnlyAccessPods []*v1.Pod) {
		dliReadOnlyAccessPod := createPod(ctx, "default", place)
		pliFullAccessPod := createPod(enablePLI(ctx), pliFullAccessSA.Name, place)
		pliReadOnlyAccessPod := createPod(enablePLI(ctx), pliReadOnlyAccessSA.Name, place)
		return []*v1.Pod{pliFullAccessPod}, []*v1.Pod{dliReadOnlyAccessPod, pliReadOnlyAccessPod}
	}

	// writeAndVerifyTestFile writes a test file with content derived from seed and verifies it can be read.
	writeAndVerifyTestFile := func(ctx context.Context, pods []*v1.Pod, seed int64) (testFile string, testWriteSize int) {
		testWriteSize = 1024
		testFile = filepath.Join(e2epod.VolumeMountPath1, "test.txt")
		for _, pod := range pods {
			checkWriteToPathSucceed(ctx, f, pod, testFile, testWriteSize, seed)
			checkReadFromPathSucceed(ctx, f, pod, testFile, testWriteSize, seed)
		}
		return
	}

	// verifyReadOnlyAccess verifies pods can list but not write
	verifyReadOnlyAccess := func(ctx context.Context, pods []*v1.Pod, testFile string, testWriteSize int, seed int64) {
		for _, pod := range pods {
			checkListingPathSucceed(ctx, f, pod, e2epod.VolumeMountPath1)
			checkWriteToPathFails(ctx, f, pod, testFile, testWriteSize, seed)
		}
	}

	// setupTestEnvironment prepares the test environment with OIDC and Helm
	setupTestEnvironment := func(ctx context.Context) (*cli.EnvSettings, *action.Configuration) {
		oidcProvider = oidcProviderForCluster(ctx, f)
		if oidcProvider == "" {
			Fail("Please configure OIDC provider for the testing cluster")
		}
		settings, cfg := initHelmClient()
		uninstallCSIDriver(cfg)
		return settings, cfg
	}

	// verifyWorkloadHealth checks if pods can perform expected operations
	verifyWorkloadHealth := func(ctx context.Context, fullAccessPods, readOnlyPods []*v1.Pod, testFile string, testWriteSize int, seed int64) {
		for _, pod := range fullAccessPods {
			checkReadFromPathSucceed(ctx, f, pod, testFile, testWriteSize, seed)
			checkBasicFileOperations(ctx, pod)
		}
		for _, pod := range readOnlyPods {
			checkListingPathSucceed(ctx, f, pod, e2epod.VolumeMountPath1)
			checkWriteToPathFails(ctx, f, pod, testFile, testWriteSize, seed)
		}
	}

	// createPodWithoutWaitingForRunning creates a Pod using a new volume, and returns without waiting for it to run.
	createPodWithoutWaitingForRunning := func(ctx context.Context, serviceAccount string, schedulingGates []string) *v1.Pod {
		vol := createVolumeResourceWithMountOptions(ctx, l.config, pattern, []string{"debug", "debug-crt", "allow-delete"})
		deferCleanup(vol.CleanupResource)
		pod := e2epod.MakePod(f.Namespace.Name, nil, []*v1.PersistentVolumeClaim{vol.Pvc}, admissionapi.LevelBaseline, "")
		pod.Spec.ServiceAccountName = serviceAccount
		for _, gate := range schedulingGates {
			pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, v1.PodSchedulingGate{Name: gate})
		}
		pod, err := createPodWithoutWaiting(ctx, f.ClientSet, f.Namespace.Name, pod)
		framework.ExpectNoError(err)
		deferCleanup(func(ctx context.Context) error { return e2epod.DeletePodWithWait(ctx, f.ClientSet, pod) })
		return pod
	}

	// migrationWorkloads are the workloads stuck on V2 when the driver is upgraded to V3.
	type migrationWorkloads struct {
		// pendingMountpointPod's V2 Mountpoint Pod can't be scheduled, so its volume never mounts on V2.
		pendingMountpointPod *v1.Pod
		v2MountpointPodName  string
		// gated carries V2's headroom scheduling gate, so it's never scheduled on V2.
		gated *v1.Pod
	}

	// createMigrationWorkloads creates the workloads stuck on V2, and checks that they are stuck.
	createMigrationWorkloads := func(ctx context.Context, sa *v1.ServiceAccount) migrationWorkloads {
		By("Creating a workload whose V2 Mountpoint Pod stays Pending")
		pendingCtx := contextWithVolumeAttributes(ctx, map[string]string{
			"authenticationSource":                       "pod",
			"mountpointContainerResourcesRequestsMemory": v2UnschedulableMemoryRequest,
		})
		w := migrationWorkloads{pendingMountpointPod: createPodWithoutWaitingForRunning(pendingCtx, sa.Name, nil)}
		w.v2MountpointPodName = waitForV2MountpointPodPending(ctx, f, w.pendingMountpointPod)

		By("Creating a workload carrying V2's headroom scheduling gate")
		w.gated = createPodWithoutWaitingForRunning(enablePLI(ctx), sa.Name, []string{mppod.SchedulingGateReserveHeadroomForMountpointPod})
		// With headroom off, the V2 controller leaves the gate in place.
		gomega.Consistently(ctx, func(ctx context.Context) (string, error) {
			pod, err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Get(ctx, w.gated.Name, metav1.GetOptions{})
			if err != nil {
				return "", err
			}
			return pod.Spec.NodeName, nil
		}).WithTimeout(30*time.Second).WithPolling(5*time.Second).Should(gomega.BeEmpty(), "expected the gated workload to stay unscheduled on V2")
		return w
	}

	// verifyMigrationWorkloadsRecover checks that V3 starts both workloads stuck on V2, and returns them.
	verifyMigrationWorkloadsRecover := func(ctx context.Context, w migrationWorkloads) []*v1.Pod {
		By("Checking that V3 removed V2's headroom scheduling gate")
		gomega.Eventually(ctx, func(ctx context.Context) ([]v1.PodSchedulingGate, error) {
			pod, err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Get(ctx, w.gated.Name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			return pod.Spec.SchedulingGates, nil
		}).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(gomega.BeEmpty(), "expected V3 to remove V2's headroom scheduling gate")

		By("Checking that both workloads stuck on V2 run on V3")
		var pods []*v1.Pod
		for _, pod := range []*v1.Pod{w.pendingMountpointPod, w.gated} {
			framework.ExpectNoError(e2epod.WaitForPodNameRunningInNamespace(ctx, f.ClientSet, pod.Name, f.Namespace.Name))
			running, err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Get(ctx, pod.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			pods = append(pods, running)
		}

		// The V2 Mountpoint Pod is still Pending, so the volume that just mounted is a V3 mount.
		mpPod, err := f.ClientSet.CoreV1().Pods(mountpointNamespace).Get(ctx, w.v2MountpointPodName, metav1.GetOptions{})
		framework.ExpectNoError(err, "getting the V2 Mountpoint Pod while its workload runs")
		gomega.Expect(mpPod.Status.Phase).To(gomega.Equal(v1.PodPending), "expected the V2 Mountpoint Pod to stay Pending, so the workload's volume is a V3 mount")
		return pods
	}

	// verifyPendingMountpointPodCleanedUp deletes the workload whose V2 Mountpoint Pod stayed Pending, and checks that
	// V3 deletes that Mountpoint Pod.
	verifyPendingMountpointPodCleanedUp := func(ctx context.Context, w migrationWorkloads) {
		By("Deleting the workload whose V2 Mountpoint Pod stayed Pending, and waiting for V3 to delete that Pod")
		framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, w.pendingMountpointPod))
		gomega.Eventually(ctx, func(ctx context.Context) (bool, error) {
			_, err := f.ClientSet.CoreV1().Pods(mountpointNamespace).Get(ctx, w.v2MountpointPodName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}).WithTimeout(migrationCleanupTimeout).WithPolling(15*time.Second).Should(gomega.BeTrue(),
			"expected V3 to delete the V2 Mountpoint Pod left Pending once its workload was gone")
	}

	// runUpgradeTest performs the complete upgrade test workflow
	runUpgradeTest := func(ctx context.Context, fromVersion, toVersion string, useSourceBuild bool) {
		settings, cfg := setupTestEnvironment(ctx)
		framework.Logf("Testing upgrade from %q to %q...", fromVersion, toVersion)
		isMajorVersionUpgrade := crossesMajorVersion(fromVersion, toVersion)
		isV2ToV3Migration := isV2ToV3Upgrade(fromVersion, toVersion)
		isV3Skew := isDaemonsetSkewUpgrade(fromVersion, toVersion)
		framework.Logf("Major version upgrade: %t, V2 to V3 migration: %t, V3 skew: %t", isMajorVersionUpgrade, isV2ToV3Migration, isV3Skew)

		// Install the previous version with token expiration patching
		chartPath := pullCSIDriver(settings, cfg, fromVersion)
		installCSIDriver(cfg, fromVersion, chartPath)

		// On a V3 skew run, skewNode is the node whose Mountpoint Runner is recycled after the upgrade, so the
		// rolled-back CSI node serves mounts on a new Mountpoint Runner there. Set A to D stay off it: recycling a
		// Mountpoint Runner breaks every mount on
		// its node. Set E and F run on it. On other runs, every set goes anywhere.
		var skewNode, oldImage string
		var placeOffSkewNode, placeOnSkewNode placement
		if isV3Skew {
			skewNode = pickSkewNode(ctx, f)
			placeOffSkewNode, placeOnSkewNode = offNode(skewNode), onNode(skewNode)
			oldImage = csiNodeImageOn(ctx, f, skewNode)
			framework.Logf("Node %q will run the new Mountpoint Runner under the rolled-back CSI node", skewNode)
		}

		// Configure driver-level IRSA with "S3ReadOnlyAccess" policy
		updateCSIDriversServiceAccountRole(ctx, oidcProvider, iamPolicyS3ReadOnlyAccess)
		// Create two SAs for pod-level IRSA with "S3FullAccess" and "S3ReadOnlyAccess" policies
		pliFullAccessSA, pliReadOnlyAccessSA := createServiceAccountWithPolicy(ctx, iamPolicyS3FullAccess), createServiceAccountWithPolicy(ctx, iamPolicyS3ReadOnlyAccess)

		// To test both upgrade termination and rollback scenarios, we create 5 sets of workloads, and a 6th on V3 skew runs:

		// Set		|Created When	| Purpose									|Terminated When
		//__________|_______________|___________________________________________|_________________________
		// Set A	|Before upgrade	| Test pre-upgrade workloads on rollback	|After rollback monitoring
		// Set B	|Before upgrade	| Test upgrade + termination after upgrade	|After upgrade monitoring
		// Set C	|After upgrade	| Test upgrade + termination after upgrade	|After upgrade monitoring
		// Set D	|After upgrade	| Test new version works; on same-major runs, verify it survives rollback	|Major-version upgrade: before rollback. Otherwise: after rollback monitoring
		// Set E	|After rollback	| Test new workload creation post-rollback	|After rollback monitoring
		// Set F	|After upgrade	| V3 skew runs: test the previous CSI node on the new Mountpoint Runner	|After rollback monitoring
		//
		// On a V3 skew run, the Mountpoint Runner uses OnDelete, so the sets are served by (CSI node / Mountpoint Runner):
		//
		// Set		|Node			|After upgrade	|After rollback
		//__________|_______________|_______________|_______________
		// Set A	|not skewNode	|new / old		|old / old
		// Set B	|not skewNode	|new / old		|-
		// Set C	|not skewNode	|new / old		|-
		// Set D	|not skewNode	|new / old		|old / old
		// Set E	|skewNode		|-				|old / new
		// Set F	|skewNode		|new / new		|old / new

		// Create Set A + Set B (for upgrade test + rollback test)
		framework.Logf("Creating Set A and Set B workloads before upgrade...")
		fullAccessPodsSetA, readOnlyAccessPodsSetA := createTestWorkloads(ctx, pliFullAccessSA, pliReadOnlyAccessSA, placeOffSkewNode)
		fullAccessPodsSetB, readOnlyAccessPodsSetB := createTestWorkloads(ctx, pliFullAccessSA, pliReadOnlyAccessSA, placeOffSkewNode)

		// One seed for all sets: monitoring verifies every pod against a single seed.
		seed := time.Now().UTC().UnixNano()

		// Test Set A workloads
		framework.Logf("Testing Set A workloads...")
		testFile, testWriteSize := writeAndVerifyTestFile(ctx, fullAccessPodsSetA, seed)
		verifyReadOnlyAccess(ctx, readOnlyAccessPodsSetA, testFile, testWriteSize, seed)

		// Test Set B workloads
		framework.Logf("Testing Set B workloads...")
		testFile, testWriteSize = writeAndVerifyTestFile(ctx, fullAccessPodsSetB, seed)
		verifyReadOnlyAccess(ctx, readOnlyAccessPodsSetB, testFile, testWriteSize, seed)

		var migration migrationWorkloads
		if isV2ToV3Migration {
			migration = createMigrationWorkloads(ctx, pliFullAccessSA)
		}

		// Upgrade to the new version with token expiration patching
		if useSourceBuild {
			chartPath = packageHelmChartFromSource(toVersion)
		} else {
			chartPath = pullCSIDriver(settings, cfg, toVersion)
		}
		upgradeCSIDriver(cfg, f, toVersion, chartPath, useSourceBuild, isV2ToV3Migration)

		var newImage string
		if isV3Skew {
			// The Mountpoint Runner uses OnDelete, so every one still runs the previous version under the new CSI node.
			newImage = waitForCSINodeImageChange(ctx, f, skewNode, oldImage)
			By(fmt.Sprintf("Recycling the Mountpoint Runner on %s, so it runs the new version", skewNode))
			killMounterPodOnNode(ctx, f, skewNode)
			waitForRunnerImage(ctx, f, skewNode, newImage)
		}

		// Create Set C + Set D after the upgrade
		framework.Logf("Creating Set C and Set D workloads after upgrade...")
		fullAccessPodsSetC, readOnlyAccessPodsSetC := createTestWorkloads(ctx, pliFullAccessSA, pliReadOnlyAccessSA, placeOffSkewNode)
		fullAccessPodsSetD, readOnlyAccessPodsSetD := createTestWorkloads(ctx, pliFullAccessSA, pliReadOnlyAccessSA, placeOffSkewNode)
		if isV3Skew {
			// Set C and D run the new CSI node on the old Mountpoint Runner, unless the Runner DaemonSet doesn't use OnDelete.
			var nodes []string
			for _, pod := range slices.Concat(fullAccessPodsSetC, readOnlyAccessPodsSetC, fullAccessPodsSetD, readOnlyAccessPodsSetD) {
				if !slices.Contains(nodes, pod.Spec.NodeName) {
					nodes = append(nodes, pod.Spec.NodeName)
				}
			}
			for _, node := range nodes {
				waitForCSINodeImage(ctx, f, node, newImage)
				waitForRunnerImage(ctx, f, node, oldImage)
			}
		}
		var fullAccessPodsSetF, readOnlyAccessPodsSetF []*v1.Pod
		if isV3Skew {
			framework.Logf("Creating Set F workloads on %s, which runs the new Mountpoint Runner...", skewNode)
			fullAccessPodsSetF, readOnlyAccessPodsSetF = createTestWorkloads(ctx, pliFullAccessSA, pliReadOnlyAccessSA, placeOnSkewNode)
		}

		// Test Set C workloads
		framework.Logf("Testing Set C workloads...")
		testFile, testWriteSize = writeAndVerifyTestFile(ctx, fullAccessPodsSetC, seed)
		verifyReadOnlyAccess(ctx, readOnlyAccessPodsSetC, testFile, testWriteSize, seed)

		// Test Set D workloads
		framework.Logf("Testing Set D workloads...")
		testFile, testWriteSize = writeAndVerifyTestFile(ctx, fullAccessPodsSetD, seed)
		verifyReadOnlyAccess(ctx, readOnlyAccessPodsSetD, testFile, testWriteSize, seed)

		if isV3Skew {
			framework.Logf("Testing Set F workloads...")
			testFile, testWriteSize = writeAndVerifyTestFile(ctx, fullAccessPodsSetF, seed)
			verifyReadOnlyAccess(ctx, readOnlyAccessPodsSetF, testFile, testWriteSize, seed)
		}

		var migrationPods []*v1.Pod
		if isV2ToV3Migration {
			migrationPods = verifyMigrationWorkloadsRecover(ctx, migration)
			framework.Logf("Testing the workloads that were stuck on V2...")
			testFile, testWriteSize = writeAndVerifyTestFile(ctx, migrationPods, seed)
		}

		// Ensure the workloads are still healthy
		framework.Logf("Monitoring all 12 workloads (Set A + B + C + D), the %d of Set F, and the %d that were stuck on V2, for %d minutes...",
			len(fullAccessPodsSetF)+len(readOnlyAccessPodsSetF), len(migrationPods), UPGRADE_TEST_DURATION_IN_MINUTES)
		allFullAccessAfterUpgrade := slices.Concat(fullAccessPodsSetA, fullAccessPodsSetB, fullAccessPodsSetC, fullAccessPodsSetD, fullAccessPodsSetF, migrationPods)
		allReadOnlyAfterUpgrade := slices.Concat(readOnlyAccessPodsSetA, readOnlyAccessPodsSetB, readOnlyAccessPodsSetC, readOnlyAccessPodsSetD, readOnlyAccessPodsSetF)

		monitorWorkloadsForDuration(ctx, allFullAccessAfterUpgrade, allReadOnlyAfterUpgrade, testFile, testWriteSize, seed, UPGRADE_TEST_DURATION_IN_MINUTES*time.Minute, "upgrade", verifyWorkloadHealth)

		// Terminate Set B + Set C (test termination after upgrade)
		framework.Logf("Terminating Set B and Set C workloads to test termination after upgrade...")
		for _, pod := range slices.Concat(fullAccessPodsSetB, readOnlyAccessPodsSetB, fullAccessPodsSetC, readOnlyAccessPodsSetC) {
			framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, pod), "terminating %s", pod.Name)
		}
		framework.Logf("Set B and Set C terminated successfully.")

		if isV2ToV3Migration {
			verifyPendingMountpointPodCleanedUp(ctx, migration)
			// V2 can't serve V3 mounts, so the gated workload, which only ran on V3, can't survive the rollback either.
			framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, migration.gated))
		}
		// Set D was created on the new version. On a MAJOR version upgrade, rolling the driver
		// back to the previous major version cannot serve mounts created by the new major
		// version, so Set D must be terminated before rollback.
		if isMajorVersionUpgrade {
			framework.Logf("Major version upgrade: Set A remains running, terminating Set D workloads before rollback (new-version workloads can't survive rollback to the previous major)...")
			for _, pod := range slices.Concat(fullAccessPodsSetD, readOnlyAccessPodsSetD) {
				framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, pod), "terminating %s", pod.Name)
			}
		} else {
			framework.Logf("Set A and Set D remain running.")
		}

		framework.Logf("Upgrade phase completed successfully, proceeding to rollback test...")

		// Rollback phase - only runs if upgrade succeeded
		// Rollback failures are non-fatal and logged as warnings

		rollbackSucceeded := true
		func() {
			defer func() {
				if r := recover(); r != nil {
					rollbackSucceeded = false
					framework.Logf("WARNING: Rollback phase failed with panic: %v", r)
				}
			}()

			// Perform rollback
			rollbackCSIDriver(cfg, f)

			if isV3Skew {
				// Set F's mounts, and Set E's below, are now served by the previous CSI node on the new Mountpoint Runner.
				waitForCSINodeImage(ctx, f, skewNode, oldImage)
				waitForRunnerImage(ctx, f, skewNode, newImage)
			}

			// Create Set E after rollback
			framework.Logf("Creating Set E workloads after rollback...")
			fullAccessPodsSetE, readOnlyAccessPodsSetE := createTestWorkloads(ctx, pliFullAccessSA, pliReadOnlyAccessSA, placeOnSkewNode)

			// Test Set E workloads
			framework.Logf("Testing Set E workloads...")
			testFile, testWriteSize = writeAndVerifyTestFile(ctx, fullAccessPodsSetE, seed)
			verifyReadOnlyAccess(ctx, readOnlyAccessPodsSetE, testFile, testWriteSize, seed)

			// Monitor Set A + E (+ Set D on non-major version upgrade runs) after rollback.
			allFullAccessAfterRollback := slices.Concat(fullAccessPodsSetA, fullAccessPodsSetE, fullAccessPodsSetF)
			allReadOnlyAfterRollback := slices.Concat(readOnlyAccessPodsSetA, readOnlyAccessPodsSetE, readOnlyAccessPodsSetF)
			if !isMajorVersionUpgrade {
				allFullAccessAfterRollback = slices.Concat(allFullAccessAfterRollback, fullAccessPodsSetD)
				allReadOnlyAfterRollback = slices.Concat(allReadOnlyAfterRollback, readOnlyAccessPodsSetD)
			}
			framework.Logf("Monitoring workloads (Set A + E%s%s) for %d minutes after rollback...",
				map[bool]string{true: "", false: " + D"}[isMajorVersionUpgrade], map[bool]string{true: " + F", false: ""}[isV3Skew],
				ROLLBACK_TEST_DURATION_IN_MINUTES)

			monitorWorkloadsForDuration(ctx, allFullAccessAfterRollback, allReadOnlyAfterRollback, testFile, testWriteSize, seed, ROLLBACK_TEST_DURATION_IN_MINUTES*time.Minute, "rollback", verifyWorkloadHealth)

			// Terminate the monitored workloads (Set A + E, plus Set D on non-major version upgrade runs).
			framework.Logf("Terminating post-rollback workloads to test termination after rollback...")
			podsToTerminate := slices.Concat(fullAccessPodsSetA, readOnlyAccessPodsSetA, fullAccessPodsSetE, readOnlyAccessPodsSetE,
				fullAccessPodsSetF, readOnlyAccessPodsSetF)
			if !isMajorVersionUpgrade {
				podsToTerminate = slices.Concat(podsToTerminate, fullAccessPodsSetD, readOnlyAccessPodsSetD)
			}
			for _, pod := range podsToTerminate {
				framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, pod), "terminating %s", pod.Name)
			}
			framework.Logf("Post-rollback workloads terminated successfully")
		}()

		// Log rollback outcome with GitHub Actions annotation if failed
		if rollbackSucceeded {
			framework.Logf("Rollback phase completed successfully")
		} else {
			fmt.Println("::warning file=upgrade_and_rollback.go,line=318::Rollback phase failed but upgrade succeeded - test marked as passed")
			framework.Logf("WARNING: Rollback phase failed, but test is still marked as passed since upgrade succeeded")
		}
	}

	BeforeEach(func(ctx context.Context) {
		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		DeferCleanup(cleanup)
	})

	if helmChartPreviousVersion == "" && helmChartNewVersion == "" {
		// Run upgrade to current commit test
		It("Upgrade to current commit from latest release without interrupting workloads", func(ctx context.Context) {
			if helmChartContainerRepository == "" || helmChartContainerTag == "" {
				Fail("Please set container repository and tag using `REPOSITORY` and `TAG` environment variables")
			}

			settings, cfg := setupTestEnvironment(ctx)
			latestVersion := getLatestReleasedVersion(settings, cfg)
			runUpgradeTest(ctx, latestVersion, sourceBuildVersion, true)
		})
	} else {
		// Run version-to-version upgrade test
		It("Upgrade between specified versions without interrupting the workloads", func(ctx context.Context) {
			for name, v := range map[string]string{
				"MOUNTPOINT_CSI_DRIVER_PREVIOUS_VERSION": helmChartPreviousVersion,
				"MOUNTPOINT_CSI_DRIVER_NEW_VERSION":      helmChartNewVersion,
			} {
				if _, ok := majorVersion(v); !ok {
					Fail(fmt.Sprintf("`%s` is %q: set both it and the other version to a chart version, e.g. 2.9.2, or "+
						"0.0.0-source for the current commit, or leave both empty to upgrade from the latest release to the "+
						"current commit", name, v))
				}
			}

			_, _ = setupTestEnvironment(ctx)
			framework.Logf("Testing upgrade from %q to %q...", helmChartPreviousVersion, helmChartNewVersion)

			useSourceBuild := isSourceBuild(helmChartNewVersion)
			runUpgradeTest(ctx, helmChartPreviousVersion, helmChartNewVersion, useSourceBuild)
		})
	}
}

// buildHelmValuesBase creates Helm values for installation of the previous version, and the base of the new version's,
// without image overrides so the chart's default image would be used.
//
// Both get the V3 Mountpoint Runner values. A V3 previous version's Mountpoint Runners keep serving after the upgrade
// (OnDelete), with the volume limit they were installed with, so they need room for the sets created then. V1 and V2
// charts have no `mountpointRunner` values, so they ignore them.
func buildHelmValuesBase() map[string]any {
	return map[string]any{
		"unsupportedDevInstall": true,
		"node": map[string]any{
			"podInfoOnMountCompat": map[string]any{
				"enable": "true",
			},
		},
		// Disable maxVolumesPerNode limit for tests — the upgrade test creates 12+ PVs on a single node.
		"mountpointRunner": map[string]any{
			"maxVolumesPerNode":   0,
			"memoryLimitStrategy": "none",
			"resources":           map[string]any{"requests": map[string]any{"cpu": "500m", "memory": "2Gi"}},
		},
	}
}

// buildHelmValuesForUpgrade creates Helm values for install/upgrade of the new version.
// With useSourceBuild, it overrides the image fields to use the CI-built container from the current commit. Otherwise
// the new version is a released chart, which uses its own released image.
// isV2ToV3Migration turns on removing V2's headroom scheduling gate.
func buildHelmValuesForUpgrade(useSourceBuild, isV2ToV3Migration bool) map[string]any {
	values := buildHelmValuesBase()
	if useSourceBuild && helmChartContainerRepository != "" && helmChartContainerTag != "" {
		values["image"] = map[string]any{
			"repository": helmChartContainerRepository,
			"tag":        helmChartContainerTag,
			"pullPolicy": "Always",
		}
	}
	if isV2ToV3Migration {
		// The workload carrying V2's headroom scheduling gate needs V3 to remove it.
		values["experimental"] = map[string]any{"reserveHeadroomForMountpointPods": true}
	}
	return values
}

// getLatestReleasedVersion retrieves the latest published release version to upgrade from.
// If the current chart version is published, it returns that version.
// Otherwise, it returns the latest published release less than the current version.
func getLatestReleasedVersion(settings *cli.EnvSettings, cfg *action.Configuration) string {
	// Load current chart version
	chart, err := loader.Load(helmChartSource)
	framework.ExpectNoError(err)
	chartVersion := chart.Metadata.Version
	framework.Logf("Current chart version: %s", chartVersion)

	allVersions := getAllPublishedVersions()

	// If chart version is published, use it
	if slices.Contains(allVersions, chartVersion) {
		framework.Logf("Chart version %s is published, using it for upgrade test", chartVersion)
		return chartVersion
	}

	// Chart version not published, find latest version less than current.
	// Compare as semver: as strings, "2.9.2" > "2.10.0".
	current, err := semver.StrictNewVersion(chartVersion)
	framework.ExpectNoError(err, "parsing chart version %q", chartVersion)

	var olderVersions []*semver.Version
	for _, v := range allVersions {
		parsed, err := semver.StrictNewVersion(v)
		framework.ExpectNoError(err, "parsing published version %q", v)
		if parsed.LessThan(current) {
			olderVersions = append(olderVersions, parsed)
		}
	}

	if len(olderVersions) == 0 {
		Fail(fmt.Sprintf("No published releases found older than %s", chartVersion))
	}

	latest := slices.MaxFunc(olderVersions, func(a, b *semver.Version) int { return a.Compare(b) })
	framework.Logf("Using latest published release older than %s: v%s", chartVersion, latest)
	return latest.String()
}

// getAllPublishedVersions fetches and parses all published versions from the Helm repository.
func getAllPublishedVersions() []string {
	client := &http.Client{Timeout: 30 * time.Second}

	resp, err := client.Get(helmRepo + "/index.yaml")
	framework.ExpectNoError(err)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		framework.Failf("Failed to fetch index.yaml: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	framework.ExpectNoError(err)

	var index repo.IndexFile
	err = yaml.Unmarshal(body, &index)
	framework.ExpectNoError(err)

	var allVersions []string
	if chartVersions, ok := index.Entries[helmChartName]; ok {
		for _, cv := range chartVersions {
			if !strings.Contains(cv.Version, "-") {
				allVersions = append(allVersions, cv.Version)
			}
		}
	}

	if len(allVersions) == 0 {
		Fail("No published releases found in Helm repository")
	}

	return allVersions
}

// packageHelmChartFromSource creates a Helm package from the CSI Driver's source.
func packageHelmChartFromSource(version string) string {
	if helmChartContainerRepository == "" || helmChartContainerTag == "" {
		Fail("Please set container repository and tag using `REPOSITORY` and `TAG` environment variables if you want to test a source build")
	}

	out := GinkgoT().TempDir()

	packageClient := action.NewPackage()
	packageClient.Destination = out
	packageClient.Version = version

	chartPath, err := packageClient.Run(helmChartSource, map[string]any{
		"image": map[string]any{
			"repository": helmChartContainerRepository,
			"tag":        helmChartContainerTag,
		},
	})
	framework.ExpectNoError(err)
	framework.Logf("Packaged Helm chart to %q", chartPath)
	return chartPath
}

// pullCSIDriver pulls a CSI Driver version from the CSI Driver's Helm repository.
func pullCSIDriver(settings *cli.EnvSettings, cfg *action.Configuration, version string) string {
	out := GinkgoT().TempDir()

	pullClient := action.NewPullWithOpts(
		action.WithConfig(cfg))
	pullClient.RepoURL = helmRepo
	pullClient.DestDir = out
	pullClient.Settings = settings
	pullClient.Version = version

	_, err := pullClient.Run(helmChartName)
	framework.ExpectNoError(err)

	chartPath := filepath.Join(out, fmt.Sprintf("%s-%s.tgz", helmChartName, version))
	framework.Logf("Downloaded Helm chart to %q", chartPath)
	return chartPath
}

// installCSIDriver installs the CSI Driver's Helm chart to the testing cluster.
func installCSIDriver(cfg *action.Configuration, version string, chartPath string) {
	installClient := action.NewInstall(cfg)
	installClient.ReleaseName = helmReleaseName
	installClient.Namespace = helmReleaseNamespace
	installClient.Version = version
	installClient.Wait = true
	installClient.Timeout = 30 * time.Second
	installClient.PostRenderer = &tokenExpirationPostRenderer{expirationSeconds: TEST_TOKEN_EXPIRATION_SECONDS}

	chart, err := loader.Load(chartPath)
	framework.ExpectNoError(err)

	release, err := installClient.RunWithContext(context.Background(), chart, buildHelmValuesBase())
	framework.ExpectNoError(err)

	framework.Logf("Helm release %q created", release.Name)
}

// monitorWorkloadsForDuration monitors workload health for a specified duration, checking every minute and logging progress.
// TODO: track the seed per set so each set can write distinct content, which would also catch a pod reading another set's volume.
func monitorWorkloadsForDuration(
	ctx context.Context,
	fullAccessPods []*v1.Pod,
	readOnlyPods []*v1.Pod,
	testFile string,
	testWriteSize int,
	seed int64,
	duration time.Duration,
	phase string,
	verifyFunc func(context.Context, []*v1.Pod, []*v1.Pod, string, int, int64),
) {
	endTime := time.Now().Add(duration)
	for time.Now().Before(endTime) {
		framework.Logf("Checking if workloads are still healthy after %s...", phase)
		verifyFunc(ctx, fullAccessPods, readOnlyPods, testFile, testWriteSize, seed)

		if remaining := time.Until(endTime); remaining > time.Minute {
			time.Sleep(time.Minute)
		} else if remaining > 0 {
			time.Sleep(remaining)
		}
	}
}

// upgradeCSIDriver upgrades the CSI Driver's Helm chart to the new version.
func upgradeCSIDriver(cfg *action.Configuration, f *framework.Framework, version string, chartPath string, useSourceBuild, isV2ToV3Migration bool) {
	upgradeClient := action.NewUpgrade(cfg)
	upgradeClient.Namespace = helmReleaseNamespace
	upgradeClient.Version = version
	upgradeClient.Wait = true
	upgradeClient.Timeout = 30 * time.Second
	upgradeClient.PostRenderer = &tokenExpirationPostRenderer{expirationSeconds: TEST_TOKEN_EXPIRATION_SECONDS}

	chart, err := loader.Load(chartPath)
	framework.ExpectNoError(err)

	release, err := upgradeClient.RunWithContext(context.Background(), helmReleaseName, chart, buildHelmValuesForUpgrade(useSourceBuild, isV2ToV3Migration))
	framework.ExpectNoError(err)

	framework.Logf("Helm release %q updated to %v (from %q)", release.Name, version, chartPath)

	framework.ExpectNoError(waitForCSIDriverDaemonSetRollout(context.Background(), f))
}

// rollbackCSIDriver performs a rollback using Helm's rollback action.
func rollbackCSIDriver(cfg *action.Configuration, f *framework.Framework) {

	rollbackClient := action.NewRollback(cfg)
	rollbackClient.Wait = true
	rollbackClient.Timeout = 30 * time.Second
	// Version = 0 means rollback to previous revision https://github.com/helm/helm/blob/e31a078e/pkg/action/rollback.go#L129-L132
	rollbackClient.Version = 0

	err := rollbackClient.Run(helmReleaseName)
	framework.ExpectNoError(err, "Failed to rollback CSI Driver")

	framework.Logf("Helm release %q rolled back successfully", helmReleaseName)

	// Wait for DaemonSet to rollout with old version
	framework.ExpectNoError(waitForCSIDriverDaemonSetRollout(context.Background(), f))
}

// uninstallCSIDriver uninstalls the CSI Driver's Helm chart from the testing cluster.
func uninstallCSIDriver(cfg *action.Configuration) {
	uninstallClient := action.NewUninstall(cfg)
	uninstallClient.DeletionPropagation = "foreground"
	uninstallClient.Wait = true
	uninstallClient.IgnoreNotFound = true
	uninstallClient.Timeout = 30 * time.Second

	framework.Logf("Uninstalling Helm release %q", helmReleaseName)

	_, err := uninstallClient.Run(helmReleaseName)
	framework.ExpectNoError(err)
}

// initHelmClient initialises Helm client and returns the configuration to use in further operations.
func initHelmClient() (*cli.EnvSettings, *action.Configuration) {
	logger := log.Default()
	settings := cli.New()

	actionConfig := new(action.Configuration)
	err := actionConfig.Init(
		settings.RESTClientGetter(),
		helmReleaseNamespace,
		os.Getenv("HELM_DRIVER"),
		logger.Printf)
	framework.ExpectNoError(err)

	return settings, actionConfig
}

// waitForCSIDriverDaemonSetRollout waits until the CSI Driver's DaemonSet is ready after an upgrade.
func waitForCSIDriverDaemonSetRollout(ctx context.Context, f *framework.Framework) error {
	framework.Logf("Waiting for %q to ready", csiDriverDaemonSetName)

	err := framework.Gomega().
		Eventually(ctx, (func(ctx context.Context) error {
			ds := csiDriverDaemonSet(ctx, f)

			desired, scheduled, ready := ds.Status.DesiredNumberScheduled, ds.Status.CurrentNumberScheduled, ds.Status.NumberReady
			if desired != scheduled && desired != ready {
				return fmt.Errorf("DaemonSet is not ready. DesiredScheduled: %d, CurrentScheduled: %d, Ready: %d", desired, scheduled, ready)
			}

			return nil
		})).
		WithTimeout(1 * time.Minute).
		WithPolling(10 * time.Second).
		Should(gomega.BeNil())
	if err != nil {
		return err
	}
	framework.Logf("%q is ready", csiDriverDaemonSetName)
	return nil
}

// waitForV2MountpointPodPending waits until the V2 controller has created a Mountpoint Pod for the workload's volume
// and the scheduler has found no node for it, and returns the Mountpoint Pod's name.
func waitForV2MountpointPodPending(ctx context.Context, f *framework.Framework, workload *v1.Pod) string {
	var mpPodName string
	gomega.Eventually(ctx, func(ctx context.Context) error {
		name, err := v2MountpointPodForWorkload(ctx, f, workload)
		if err != nil {
			return err
		}
		pod, err := f.ClientSet.CoreV1().Pods(mountpointNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		for _, cond := range pod.Status.Conditions {
			if cond.Type == v1.PodScheduled && cond.Status == v1.ConditionFalse && cond.Reason == v1.PodReasonUnschedulable {
				mpPodName = name
				return nil
			}
		}
		return fmt.Errorf("V2 Mountpoint Pod %q isn't unschedulable yet (phase %s)", name, pod.Status.Phase)
	}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(gomega.Succeed())
	framework.Logf("V2 Mountpoint Pod %q for workload %q is Pending: no node fits it", mpPodName, workload.Name)
	return mpPodName
}

// v2MountpointPodForWorkload returns the name of the V2 Mountpoint Pod that a MountpointS3PodAttachment assigns to the
// workload.
func v2MountpointPodForWorkload(ctx context.Context, f *framework.Framework, workload *v1.Pod) (string, error) {
	list, err := f.DynamicClient.Resource(s3paGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for i := range list.Items {
		var s3pa crdv2.MountpointS3PodAttachment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, &s3pa); err != nil {
			return "", err
		}
		for mpPodName, attachments := range s3pa.Spec.MountpointS3PodAttachments {
			for _, attachment := range attachments {
				if attachment.WorkloadPodUID == string(workload.UID) {
					return mpPodName, nil
				}
			}
		}
	}
	return "", fmt.Errorf("no MountpointS3PodAttachment references workload %q yet", workload.Name)
}

// placement places a workload on the nodes it allows. The zero placement allows every node.
type placement struct {
	node string
	on   bool
}

// onNode allows only node.
func onNode(node string) placement { return placement{node: node, on: true} }

// offNode allows every node but node.
func offNode(node string) placement { return placement{node: node} }

// apply sets pod's node affinity to p.
func (p placement) apply(pod *v1.Pod) {
	if p.node == "" {
		return
	}
	op := v1.NodeSelectorOpNotIn
	if p.on {
		op = v1.NodeSelectorOpIn
	}
	pod.Spec.Affinity = &v1.Affinity{NodeAffinity: &v1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{
			MatchFields: []v1.NodeSelectorRequirement{{Key: metav1.ObjectNameField, Operator: op, Values: []string{p.node}}},
		}}},
	}}
}

// pickSkewNode returns a ready, schedulable node running both a CSI node and a Mountpoint Runner to recycle it on,
// failing if no other such node is left for the sets that must stay off it.
func pickSkewNode(ctx context.Context, f *framework.Framework) string {
	GinkgoHelper()
	var candidates []string
	// Helm's Wait skips the OnDelete Mountpoint Runner DaemonSet, and waits for the CSI node DaemonSet only up to its
	// maxUnavailable, so their Pods may still be starting.
	gomega.Eventually(ctx, func(ctx context.Context) (int, error) {
		candidates = nil
		nodes, err := e2enode.GetReadySchedulableNodes(ctx, f.ClientSet)
		if err != nil {
			return 0, err
		}
		for _, node := range nodes.Items {
			_, csiErr := soleContainerImageOn(ctx, f, csiNodePodLabel, csiNodeContainerName, node.Name)
			_, runnerErr := soleContainerImageOn(ctx, f, mounterPodLabel, mounterContainerName, node.Name)
			if csiErr == nil && runnerErr == nil {
				candidates = append(candidates, node.Name)
			}
		}
		return len(candidates), nil
	}).WithTimeout(3*time.Minute).WithPolling(5*time.Second).Should(gomega.BeNumerically(">=", 2),
		"a V3 skew upgrade test needs at least 2 ready schedulable nodes running the driver")
	slices.Sort(candidates)
	return candidates[0]
}

// csiNodeImageOn returns the s3-plugin image of the CSI node pod on node.
func csiNodeImageOn(ctx context.Context, f *framework.Framework, node string) string {
	GinkgoHelper()
	var image string
	gomega.Eventually(ctx, func(ctx context.Context) error {
		img, err := soleContainerImageOn(ctx, f, csiNodePodLabel, csiNodeContainerName, node)
		image = img
		return err
	}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(gomega.Succeed())
	return image
}

// waitForCSINodeImageChange waits until the CSI node pod on node runs an image other than old, and returns it.
func waitForCSINodeImageChange(ctx context.Context, f *framework.Framework, node, old string) string {
	GinkgoHelper()
	var image string
	gomega.Eventually(ctx, func(ctx context.Context) (string, error) {
		img, err := soleContainerImageOn(ctx, f, csiNodePodLabel, csiNodeContainerName, node)
		if err != nil {
			return old, err
		}
		image = img
		return img, nil
	}).WithTimeout(3*time.Minute).WithPolling(5*time.Second).ShouldNot(gomega.Equal(old),
		"the CSI node on %s should run an image other than %q after the upgrade", node, old)
	framework.Logf("CSI node on %s: %q -> %q", node, old, image)
	return image
}

// waitForCSINodeImage waits until the CSI node pod on node runs image, and is Ready.
func waitForCSINodeImage(ctx context.Context, f *framework.Framework, node, image string) {
	GinkgoHelper()
	gomega.Eventually(ctx, func(ctx context.Context) (string, error) {
		return soleContainerImageOn(ctx, f, csiNodePodLabel, csiNodeContainerName, node)
	}).WithTimeout(3*time.Minute).WithPolling(5*time.Second).Should(gomega.Equal(image), "CSI node image on %s", node)
	waitForCSINodePodReady(ctx, f, node)
}

// waitForRunnerImage waits until the Mountpoint Runner Pod on node runs image, and is Ready.
func waitForRunnerImage(ctx context.Context, f *framework.Framework, node, image string) {
	GinkgoHelper()
	gomega.Eventually(ctx, func(ctx context.Context) (string, error) {
		return soleContainerImageOn(ctx, f, mounterPodLabel, mounterContainerName, node)
	}).WithTimeout(3*time.Minute).WithPolling(5*time.Second).Should(gomega.Equal(image), "Mountpoint Runner image on %s", node)
	waitForMounterPodReady(ctx, f, node)
}

// soleContainerImageOn returns the image of container in the one pod matching label on node, with an error for
// Eventually to retry on while there isn't exactly one such pod running and not being deleted.
func soleContainerImageOn(ctx context.Context, f *framework.Framework, label, container, node string) (string, error) {
	pods, err := podsOn(ctx, f, label, node)
	if err != nil {
		return "", err
	}
	var images []string
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil || pod.Status.Phase != v1.PodRunning {
			continue
		}
		for _, c := range pod.Spec.Containers {
			if c.Name == container {
				images = append(images, c.Image)
			}
		}
	}
	if len(images) != 1 {
		return "", fmt.Errorf("want 1 running %s pod on %s, got %d", label, node, len(images))
	}
	return images[0], nil
}
