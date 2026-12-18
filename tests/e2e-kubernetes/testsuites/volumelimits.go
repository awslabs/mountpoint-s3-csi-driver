/*
Copyright 2019 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Adapted from https://github.com/kubernetes/kubernetes/blob/v1.36.2/test/e2e/storage/testsuites/volumelimits.go.
// The upstream test requires dynamic provisioning; we use static provisioning with pre-created S3 buckets.

package custom_testsuites

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"
)

type s3CSIVolumeLimitsTestSuite struct {
	tsInfo storageframework.TestSuiteInfo
}

const (
	// The test uses generic pod startup / PV deletion timeouts. As it creates
	// much more volumes at once, these timeouts are multiplied by this number.
	// Using real nr. of volumes (e.g. 128 on GCE) would be really too much.
	// Upstream uses 10; we use 2 since our default maxVolumesPerNode is 10 (not 128).
	testSlowMultiplier = 2

	// How long to wait until CSINode gets attach limit from installed CSI driver.
	csiNodeInfoTimeout = 2 * time.Minute

	// How long to wait for a node to drain pre-existing S3 volumes left by prior
	// tests.
	nodeVolumeDrainTimeout = 5 * time.Minute
)

var _ storageframework.TestSuite = &s3CSIVolumeLimitsTestSuite{}

// InitS3CSIVolumeLimitsTestSuite returns s3CSIVolumeLimitsTestSuite that implements TestSuite interface
// using custom test patterns
func InitS3CSIVolumeLimitsTestSuite() storageframework.TestSuite {
	return &s3CSIVolumeLimitsTestSuite{
		tsInfo: storageframework.TestSuiteInfo{
			Name: "volumelimits",
			TestPatterns: []storageframework.TestPattern{
				storageframework.DefaultFsPreprovisionedPV,
			},
		},
	}
}

func (t *s3CSIVolumeLimitsTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *s3CSIVolumeLimitsTestSuite) SkipUnsupportedTests(driver storageframework.TestDriver, _ storageframework.TestPattern) {
	dInfo := driver.GetDriverInfo()
	if !dInfo.Capabilities[storageframework.CapVolumeLimits] {
		e2eskipper.Skipf("Driver %s does not support volume limits", dInfo.Name)
	}
}

func (t *s3CSIVolumeLimitsTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {
	type local struct {
		resources []*storageframework.VolumeResource
		config    *storageframework.PerTestConfig
	}
	var l local

	f := framework.NewFrameworkWithCustomTimeouts(NamespacePrefix+"volumelimits", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityLevel = admissionapi.LevelBaseline

	cleanup := func(ctx context.Context) {
		var errs []error
		for _, resource := range l.resources {
			errs = append(errs, resource.CleanupResource(ctx))
		}
		framework.ExpectNoError(errors.NewAggregate(errs), "while cleanup resource")
	}
	ginkgo.BeforeEach(func(ctx context.Context) {
		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		ginkgo.DeferCleanup(cleanup)
	})

	// This checks that CSIMaxVolumeLimitChecker works as expected.
	// A randomly chosen node should be able to handle as many CSI volumes as
	// it claims to handle in CSINode.Spec.Drivers[x].Allocatable.
	// The test uses one single pod with a lot of volumes to work around any
	// max pod limit on a node.
	// And one extra pod with a CSI volume should get Pending with a condition
	// that says it's unschedulable because of volume limit.
	f.It("should support volume limits", f.WithSerial(), func(ctx context.Context) {
		driverInfo := driver.GetDriverInfo()

		ginkgo.By("Picking a node")
		// Some CSI drivers are deployed to a single node (e.g csi-hostpath),
		// so we use that node instead of picking a random one.
		nodeName := l.config.ClientNodeSelection.Name
		if nodeName == "" {
			node, err := e2enode.GetRandomReadySchedulableNode(ctx, f.ClientSet)
			framework.ExpectNoError(err)
			nodeName = node.Name
		}
		framework.Logf("Selected node %s", nodeName)

		ginkgo.By("Checking node limits")
		limit, err := getCSINodeLimits(ctx, f, nodeName, driverInfo.Name)
		framework.ExpectNoError(err)
		framework.Logf("Node %s can handle %d volumes of driver %s", nodeName, limit, driverInfo.Name)

		ginkgo.By("Waiting for node to have no pre-existing S3 volumes")
		waitForNoS3VolumesOnNode(ctx, f, nodeName, driverInfo.Name)

		// Create <limit> PVCs for one gigantic pod.
		var pvcs []*v1.PersistentVolumeClaim
		ginkgo.By(fmt.Sprintf("Creating %d volume(s)", limit))
		for range limit {
			resource := createVolumeResourceWithMountOptions(ctx, l.config, pattern, nil)
			l.resources = append(l.resources, resource)
			pvcs = append(pvcs, resource.Pvc)
		}

		ginkgo.By("Creating pod to use all PVC(s)")
		// pod.Spec.NodeName should not be set directly because it will bypass the scheduler. Use SetNodeSelection instead for these 2 occurences.
		// https://github.com/kubernetes/kubernetes/blob/24e2b02af5543d7910c2bb074c7264df5a8f0467/test/e2e/framework/pod/node_selection.go#L96-L101
		selection := e2epod.NodeSelection{Name: nodeName}
		pod := e2epod.MakePod(f.Namespace.Name, nil, pvcs, admissionapi.LevelBaseline, "")
		e2epod.SetNodeSelection(&pod.Spec, selection)
		pod, err = createPodWithoutWaiting(ctx, f.ClientSet, f.Namespace.Name, pod)
		framework.ExpectNoError(err)
		defer func() {
			framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, pod))
		}()

		ginkgo.By("Waiting for the pod running")
		err = e2epod.WaitTimeoutForPodRunningInNamespace(ctx, f.ClientSet, pod.Name, f.Namespace.Name, testSlowMultiplier*f.Timeouts.PodStart)
		framework.ExpectNoError(err)

		ginkgo.By("Verifying node is now at the volume limit")
		inUse, err := countS3VolumesOnNode(ctx, f, nodeName, driverInfo.Name)
		framework.ExpectNoError(err)
		gomega.Expect(inUse).To(gomega.Equal(limit),
			"expected node %s to have %d (volume limit) volumes in use, got %d", nodeName, limit, inUse)

		ginkgo.By("Creating an extra pod with one volume to exceed the limit")
		extraResource := createVolumeResourceWithMountOptions(ctx, l.config, pattern, nil)
		l.resources = append(l.resources, extraResource)

		extraPod := e2epod.MakePod(f.Namespace.Name, nil, []*v1.PersistentVolumeClaim{extraResource.Pvc}, admissionapi.LevelBaseline, "")
		e2epod.SetNodeSelection(&extraPod.Spec, selection)
		extraPod, err = createPodWithoutWaiting(ctx, f.ClientSet, f.Namespace.Name, extraPod)
		framework.ExpectNoError(err, "creating extra pod beyond limit")
		defer func() {
			framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, extraPod))
		}()

		ginkgo.By("Waiting for the pod to get unschedulable with the right message")
		err = e2epod.WaitForPodCondition(ctx, f.ClientSet, f.Namespace.Name, extraPod.Name, "Unschedulable", f.Timeouts.PodStart, func(pod *v1.Pod) (bool, error) {
			if pod.Status.Phase == v1.PodPending {
				// Matches Message " 0/1 nodes are available: 1 node(s) exceed max volume count."
				for _, cond := range pod.Status.Conditions {
					matched := exceedsVolumeLimit.MatchString(cond.Message)
					if cond.Type == v1.PodScheduled && cond.Status == v1.ConditionFalse && cond.Reason == "Unschedulable" && matched {
						return true, nil
					}
				}
			}
			if pod.Status.Phase != v1.PodPending {
				return true, fmt.Errorf("expected pod to be in phase Pending, but got phase: %v", pod.Status.Phase)
			}
			return false, nil
		})
		framework.ExpectNoError(err)

		// The condition is on the pod; an operator watching events must also be told why it is pending.
		ginkgo.By("Checking the scheduler reported the overcommit as a Warning event")
		gomega.Eventually(ctx, func(ctx context.Context) error {
			events, err := f.ClientSet.CoreV1().Events(f.Namespace.Name).List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.kind=Pod,involvedObject.name=" + extraPod.Name,
			})
			if err != nil {
				return err
			}
			for _, event := range events.Items {
				if event.Type == v1.EventTypeWarning && event.Reason == "FailedScheduling" && exceedsVolumeLimit.MatchString(event.Message) {
					return nil
				}
			}
			return fmt.Errorf("no Warning FailedScheduling event naming the volume limit for pod %s among %d event(s)", extraPod.Name, len(events.Items))
		}).WithTimeout(f.Timeouts.PodStart).WithPolling(5 * time.Second).Should(gomega.Succeed())
	})

	// Verifies that the scheduler's volumeHandle dedup works correctly:
	// a workload reusing an already-mounted PV should be admitted without counting
	// against the volume limit (same PV = same Mountpoint process = counted once).
	f.It("should admit a pod reusing an already-mounted PV without counting it twice", f.WithSerial(), func(ctx context.Context) {
		driverInfo := driver.GetDriverInfo()

		ginkgo.By("Picking a node")
		nodeName := l.config.ClientNodeSelection.Name
		if nodeName == "" {
			node, err := e2enode.GetRandomReadySchedulableNode(ctx, f.ClientSet)
			framework.ExpectNoError(err)
			nodeName = node.Name
		}

		ginkgo.By("Checking node limits")
		limit, err := getCSINodeLimits(ctx, f, nodeName, driverInfo.Name)
		framework.ExpectNoError(err)
		framework.Logf("Node %s can handle %d volumes of driver %s", nodeName, limit, driverInfo.Name)

		ginkgo.By("Waiting for node to have no pre-existing S3 volumes")
		waitForNoS3VolumesOnNode(ctx, f, nodeName, driverInfo.Name)

		// Create <limit> PVCs for one gigantic pod.
		var pvcs []*v1.PersistentVolumeClaim
		ginkgo.By(fmt.Sprintf("Creating %d volume(s)", limit))
		for range limit {
			resource := createVolumeResourceWithMountOptions(ctx, l.config, pattern, nil)
			l.resources = append(l.resources, resource)
			pvcs = append(pvcs, resource.Pvc)
		}

		ginkgo.By("Creating pod to use all PVC(s)")
		// pod.Spec.NodeName should not be set directly because it will bypass the scheduler. Use SetNodeSelection instead for these 2 occurences.
		// https://github.com/kubernetes/kubernetes/blob/24e2b02af5543d7910c2bb074c7264df5a8f0467/test/e2e/framework/pod/node_selection.go#L96-L101
		selection := e2epod.NodeSelection{Name: nodeName}
		pod := e2epod.MakePod(f.Namespace.Name, nil, pvcs, admissionapi.LevelBaseline, "")
		e2epod.SetNodeSelection(&pod.Spec, selection)
		pod, err = createPodWithoutWaiting(ctx, f.ClientSet, f.Namespace.Name, pod)
		framework.ExpectNoError(err)
		defer func() {
			framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, pod))
		}()

		ginkgo.By("Waiting for the pod running")
		err = e2epod.WaitTimeoutForPodRunningInNamespace(ctx, f.ClientSet, pod.Name, f.Namespace.Name, testSlowMultiplier*f.Timeouts.PodStart)
		framework.ExpectNoError(err)

		ginkgo.By("Verifying node is now at the volume limit")
		inUse, err := countS3VolumesOnNode(ctx, f, nodeName, driverInfo.Name)
		framework.ExpectNoError(err)
		gomega.Expect(inUse).To(gomega.Equal(limit),
			"expected node %s to have %d (volume limit) volumes in use, got %d", nodeName, limit, inUse)

		// Create a new pod referencing an EXISTING PVC (mounted by the first pod).
		// The scheduler should admit it because the same volumeHandle is not counted twice.
		ginkgo.By("Creating a pod reusing an already-mounted PV (should not be stuck in pending)")
		sharedPod := e2epod.MakePod(f.Namespace.Name, nil, []*v1.PersistentVolumeClaim{pvcs[0]}, admissionapi.LevelBaseline, "")
		e2epod.SetNodeSelection(&sharedPod.Spec, selection)
		sharedPod, err = createPod(ctx, f.ClientSet, f.Namespace.Name, sharedPod)
		framework.ExpectNoError(err, "pod reusing an already-mounted PV should be admitted (not counted against volume limit)")
		defer func() {
			framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, sharedPod))
		}()

		ginkgo.By("Verifying node is still at the volume limit (sanity check)")
		inUse, err = countS3VolumesOnNode(ctx, f, nodeName, driverInfo.Name)
		framework.ExpectNoError(err)
		gomega.Expect(inUse).To(gomega.Equal(limit),
			"expected node %s to have %d (volume limit) volumes in use, got %d", nodeName, limit, inUse)

	})

	// The scheduler enforces CSINode's allocatable, but a pod with spec.nodeName set skips the scheduler, and the kubelet
	// doesn't check volume limits. So the Mountpoint Runner's own --max-volumes-per-node cap is the only guard left for such a pod;
	// it also covers slots the scheduler can't see, such as a cache directory still being removed.
	f.It("should refuse a mount beyond the Mountpoint Runner's volume cap when the scheduler is bypassed", f.WithSerial(), func(ctx context.Context) {
		driverInfo := driver.GetDriverInfo()

		ginkgo.By("Picking a node")
		nodeName := l.config.ClientNodeSelection.Name
		if nodeName == "" {
			node, err := e2enode.GetRandomReadySchedulableNode(ctx, f.ClientSet)
			framework.ExpectNoError(err)
			nodeName = node.Name
		}

		ginkgo.By("Reading the volume cap the Mountpoint Runner enforces")
		volumeCap := mountpointRunnerVolumeCap(ctx, f, nodeName)
		if volumeCap == 0 {
			ginkgo.Skip(fmt.Sprintf("the Mountpoint Runner on %s runs with no volume cap", nodeName))
		}
		framework.Logf("The Mountpoint Runner on %s hosts at most %d volumes", nodeName, volumeCap)

		ginkgo.By("Waiting for node to have no pre-existing S3 volumes")
		waitForNoS3VolumesOnNode(ctx, f, nodeName, driverInfo.Name)

		// One pod per volume, so deleting one frees exactly one slot.
		ginkgo.By(fmt.Sprintf("Filling the Mountpoint Runner's %d volume slots, scheduling one pod per volume", volumeCap))
		selection := e2epod.NodeSelection{Name: nodeName}
		var pods []*v1.Pod
		for range volumeCap {
			resource := createVolumeResourceWithMountOptions(ctx, l.config, pattern, nil)
			l.resources = append(l.resources, resource)
			pod := e2epod.MakePod(f.Namespace.Name, nil, []*v1.PersistentVolumeClaim{resource.Pvc}, admissionapi.LevelBaseline, "")
			e2epod.SetNodeSelection(&pod.Spec, selection)
			pod, err := createPodWithoutWaiting(ctx, f.ClientSet, f.Namespace.Name, pod)
			framework.ExpectNoError(err)
			ginkgo.DeferCleanup(e2epod.DeletePodWithWait, f.ClientSet, pod)
			pods = append(pods, pod)
		}
		for _, pod := range pods {
			framework.ExpectNoError(e2epod.WaitTimeoutForPodRunningInNamespace(ctx, f.ClientSet, pod.Name, f.Namespace.Name,
				testSlowMultiplier*f.Timeouts.PodStart))
		}

		ginkgo.By("Creating a pod with one more volume, bound to the node directly so the scheduler can't hold it back")
		extraResource := createVolumeResourceWithMountOptions(ctx, l.config, pattern, nil)
		l.resources = append(l.resources, extraResource)
		extraPod := e2epod.MakePod(f.Namespace.Name, nil, []*v1.PersistentVolumeClaim{extraResource.Pvc}, admissionapi.LevelBaseline, "")
		extraPod.Spec.NodeName = nodeName
		extraPod, err := createPodWithoutWaiting(ctx, f.ClientSet, f.Namespace.Name, extraPod)
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(e2epod.DeletePodWithWait, f.ClientSet, extraPod)

		ginkgo.By("Waiting for the Mountpoint Runner to refuse it, as a FailedMount event naming the cap")
		refusal := fmt.Sprintf("already uses all maxVolumesPerNode=%d volume slots", volumeCap)
		gomega.Eventually(ctx, func(ctx context.Context) (bool, error) {
			return podHasFailedMountContaining(ctx, f, extraPod, refusal)
		}).WithTimeout(f.Timeouts.PodStart).WithPolling(5*time.Second).Should(gomega.BeTrue(),
			"pod %s should get a FailedMount event containing %q", extraPod.Name, refusal)
		extraPod, err = f.ClientSet.CoreV1().Pods(f.Namespace.Name).Get(ctx, extraPod.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(extraPod.Status.Phase).To(gomega.Equal(v1.PodPending))

		ginkgo.By("Freeing one slot: the refused pod mounts on the kubelet's next retry")
		framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, pods[0]))
		framework.ExpectNoError(e2epod.WaitTimeoutForPodRunningInNamespace(ctx, f.ClientSet, extraPod.Name, f.Namespace.Name,
			testSlowMultiplier*f.Timeouts.PodStart))
	})

	ginkgo.It("should verify that all csinodes have volume limits", func(ctx context.Context) {
		driverInfo := driver.GetDriverInfo()
		if !driverInfo.Capabilities[storageframework.CapVolumeLimits] {
			ginkgo.Skip(fmt.Sprintf("driver %s does not support volume limits", driverInfo.Name))
		}

		nodeNames := []string{}
		if l.config.ClientNodeSelection.Name != "" {
			// Some CSI drivers are deployed to a single node (e.g csi-hostpath),
			// so we check that node instead of checking all of them
			nodeNames = append(nodeNames, l.config.ClientNodeSelection.Name)
		} else {
			nodeList, err := e2enode.GetReadySchedulableNodes(ctx, f.ClientSet)
			framework.ExpectNoError(err)
			for _, node := range nodeList.Items {
				nodeNames = append(nodeNames, node.Name)
			}
		}

		for _, nodeName := range nodeNames {
			ginkgo.By("Checking csinode limits")
			_, err := getCSINodeLimits(ctx, f, nodeName, driverInfo.Name)
			if err != nil {
				framework.Failf("Expected volume limits to be set, error: %v", err)
			}
		}
	})
}

// getCSINodeLimits reads the volume limit for the given driver from the CSINode object.
func getCSINodeLimits(ctx context.Context, f *framework.Framework, nodeName, driverName string) (int, error) {
	// Retry with a timeout, the driver might just have been installed and kubelet takes a while to publish everything.
	var limit int
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, csiNodeInfoTimeout, true, func(ctx context.Context) (bool, error) {
		csiNode, err := f.ClientSet.StorageV1().CSINodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			framework.Logf("%s", err)
			return false, nil
		}
		var csiDriver *storagev1.CSINodeDriver
		for i, c := range csiNode.Spec.Drivers {
			if c.Name == driverName {
				csiDriver = &csiNode.Spec.Drivers[i]
				break
			}
		}
		if csiDriver == nil {
			framework.Logf("CSINodeInfo does not have driver %s yet", driverName)
			return false, nil
		}
		if csiDriver.Allocatable == nil {
			return false, fmt.Errorf("CSINodeInfo does not have Allocatable for driver %s", driverName)
		}
		if csiDriver.Allocatable.Count == nil {
			return false, fmt.Errorf("CSINodeInfo does not have Allocatable.Count for driver %s", driverName)
		}
		limit = int(*csiDriver.Allocatable.Count)
		return true, nil
	})
	if err != nil {
		return 0, fmt.Errorf("could not get CSINode limit for driver %s: %w", driverName, err)
	}
	return limit, nil
}

// mountpointRunnerVolumeCap returns the --max-volumes-per-node the Mountpoint Runner on nodeName runs with, 0 meaning no cap. It reads the
// flag rather than the pod's label, as the flag is what the Mountpoint Runner enforces.
func mountpointRunnerVolumeCap(ctx context.Context, f *framework.Framework, nodeName string) int {
	ginkgo.GinkgoHelper()
	pod, err := podOnNode(ctx, f, mountpointRunnerPodLabel, nodeName)
	framework.ExpectNoError(err)
	for _, c := range pod.Spec.Containers {
		if c.Name != mountpointRunnerContainerName {
			continue
		}
		for _, arg := range c.Args {
			if value, ok := strings.CutPrefix(arg, "--max-volumes-per-node="); ok {
				n, err := strconv.Atoi(value)
				framework.ExpectNoError(err, "parsing %q on Mountpoint Runner Pod %s", arg, pod.Name)
				return n
			}
		}
	}
	return 0 // the flag's default
}

// podHasFailedMountContaining reports whether pod has a FailedMount event whose message contains substr.
func podHasFailedMountContaining(ctx context.Context, f *framework.Framework, pod *v1.Pod, substr string) (bool, error) {
	events, err := f.ClientSet.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + pod.Name,
	})
	if err != nil {
		return false, err
	}
	for _, event := range events.Items {
		if event.Reason == "FailedMount" && strings.Contains(event.Message, substr) {
			return true, nil
		}
	}
	return false, nil
}

// waitForNoS3VolumesOnNode polls until nodeName reports zero S3 volumes for the
// given driver, failing the test if it never drains within nodeVolumeDrainTimeout.
func waitForNoS3VolumesOnNode(ctx context.Context, f *framework.Framework, nodeName, driverName string) {
	gomega.Eventually(ctx, func(ctx context.Context) (int, error) {
		return countS3VolumesOnNode(ctx, f, nodeName, driverName)
	}).WithTimeout(nodeVolumeDrainTimeout).WithPolling(5*time.Second).Should(gomega.Equal(0),
		"node %s still has pre-existing %s volume(s); test requires a node with no pre-existing S3 volumes", nodeName, driverName)
}

// countS3VolumesOnNode counts distinct volumes (by volumeHandle) for the given CSI driver that are
// in use by pods scheduled on nodeName. Dedup is similar to scheduler which dedups via driverName/volumeHandle.
// See https://github.com/kubernetes/kubernetes/blob/v1.36.2/pkg/scheduler/framework/plugins/nodevolumelimits/csi.go#L451
func countS3VolumesOnNode(ctx context.Context, f *framework.Framework, nodeName, driverName string) (int, error) {
	pods, err := f.ClientSet.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return 0, fmt.Errorf("listing pods on node %s: %w", nodeName, err)
	}

	handles := map[string]struct{}{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, vol := range pod.Spec.Volumes {
			// Skip volumes without PVC.
			if vol.PersistentVolumeClaim == nil {
				continue
			}
			// Skip if the PVC can't be read / isn't bound to a PV.
			pvc, err := f.ClientSet.CoreV1().PersistentVolumeClaims(pod.Namespace).Get(ctx, vol.PersistentVolumeClaim.ClaimName, metav1.GetOptions{})
			if err != nil || pvc.Spec.VolumeName == "" {
				continue
			}
			// Skip if the PV can't be read / isn't a volume of our CSI driver.
			pv, err := f.ClientSet.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
			if err != nil || pv.Spec.CSI == nil || pv.Spec.CSI.Driver != driverName {
				continue
			}
			handles[pv.Spec.CSI.VolumeHandle] = struct{}{}
		}
	}
	return len(handles), nil
}

// exceedsVolumeLimit matches the scheduler's message for a pod that would exceed a node's volume limit,
// e.g. "0/1 nodes are available: 1 node(s) exceed max volume count."
var exceedsVolumeLimit = regexp.MustCompile(`max.+volume.+count`)
