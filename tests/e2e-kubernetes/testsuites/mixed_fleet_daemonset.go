package custom_testsuites

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"
)

const (
	// The label the chart puts on each Mountpoint Runner Pod and the node pod advertises; spelled out as the contract between the two.
	mountpointRunnerMaxVolumesLabel = "s3.csi.aws.com/max-volumes-per-node"
)

type s3CSIMixedFleetDaemonsetTestSuite struct {
	tsInfo storageframework.TestSuiteInfo
}

func InitS3CSIMixedFleetDaemonsetTestSuite() storageframework.TestSuite {
	return &s3CSIMixedFleetDaemonsetTestSuite{
		tsInfo: storageframework.TestSuiteInfo{
			Name:         "daemonset-mixed-fleet",
			TestPatterns: []storageframework.TestPattern{storageframework.DefaultFsPreprovisionedPV},
		},
	}
}

func (t *s3CSIMixedFleetDaemonsetTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *s3CSIMixedFleetDaemonsetTestSuite) SkipUnsupportedTests(_ storageframework.TestDriver, _ storageframework.TestPattern) {
}

func (t *s3CSIMixedFleetDaemonsetTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {
	f := framework.NewFrameworkWithCustomTimeouts(NamespacePrefix+"daemonset-mixed-fleet", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityLevel = admissionapi.LevelBaseline

	// Serial and Ordered: each Context reinstalls the Mountpoint Runners, which restarts every Mountpoint on every node.
	Describe("A Mountpoint Runner entry per kind of node", Ordered, ContinueOnFailure, Serial, func() {
		var (
			config     *storageframework.PerTestConfig
			release    *driverRelease
			nodeA      string
			driverName = driver.GetDriverInfo().Name
		)

		BeforeAll(func(ctx context.Context) {
			nodes, err := e2enode.GetReadySchedulableNodes(ctx, f.ClientSet)
			framework.ExpectNoError(err)
			if len(nodes.Items) < 2 {
				Skip("two entries need two nodes")
			}
			nodeA = nodes.Items[0].Name
			release = setUpDriverRelease(ctx, f)
		})

		BeforeEach(func(ctx context.Context) {
			config = driver.PrepareTest(ctx, f)
		})

		It("runs one Mountpoint Runner per node and advertises its limit, as a default install has", func(ctx context.Context) {
			expectOneMountpointRunnerPerNode(ctx, f, driverName, func(string) string { return mountpointRunnerDaemonSetName })
		})

		// Node A's entries request 2Gi, not the chart's 4Gi, so two of their Mountpoint Runners fit on one node during the overlap.
		nodeAResources := map[string]any{"requests": map[string]any{"memory": "2Gi"}}
		first := func() map[string]any {
			return map[string]any{
				"node":             map[string]any{"nodeSelector": map[string]any{"kubernetes.io/hostname": nodeA}},
				"mountpointRunner": map[string]any{"maxVolumesPerNode": 3, "resources": nodeAResources},
			}
		}

		Context("with an entry for node A, and the default pair on the other nodes", func() {
			BeforeAll(func(ctx context.Context) {
				release.upgrade(ctx, f, withAdditionalDaemonSets(release, notOn(nodeA), map[string]any{"first": first()}))
			})

			It("runs each node's own pair's Mountpoint Runner and advertises its limit", func(ctx context.Context) {
				expectOneMountpointRunnerPerNode(ctx, f, driverName, func(node string) string {
					if node == nodeA {
						return mountpointRunnerDaemonSetName + "-first"
					}
					return mountpointRunnerDaemonSetName
				})
				Expect(getCSINodeLimits(ctx, f, nodeA, driverName)).To(Equal(3))
				Expect(getCSINodeLimits(ctx, f, otherNode(ctx, f, nodeA), driverName)).To(Equal(5))
			})

			It("serves a workload on each kind of node", func(ctx context.Context) {
				for _, node := range []string{nodeA, otherNode(ctx, f, nodeA)} {
					pod, _ := writerOnNode(ctx, f, config, pattern, node)
					checkWriteAndRead(ctx, f, pod)
				}
			})
		})

		Context("with a second entry that also matches node A", func() {
			It("keeps node A's CSI node and Mountpoint Runner in use, logging the overlap, while the new pair's CSI node waits", func(ctx context.Context) {
				running, runningPV := writerOnNode(ctx, f, config, pattern, nodeA)
				servedBy := servingMountpointRunner(ctx, f, nodeA, runningPV)
				working := nodePodOf(ctx, f, csiDriverDaemonSetName+"-first", nodeA)

				// A different rule from first's, as two identical placements are rejected at install, and first's limit, so node A
				// advertises 3 whichever Mountpoint Runner it picks.
				extra := map[string]any{
					"node": map[string]any{"affinity": map[string]any{"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
						"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{
							map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{nodeA}}}}}}}}},
					"mountpointRunner": map[string]any{"maxVolumesPerNode": 3, "resources": nodeAResources},
				}
				// The new pair's CSI node waits for node A's lock, while a mount uses first's Mountpoint Runner.
				release.upgradeOnly(ctx, withAdditionalDaemonSets(release, notOn(nodeA), map[string]any{"first": first(), "extra": extra}))
				waitForDaemonSetReady(ctx, f, mountpointRunnerDaemonSetName+"-extra", mountpointRunnerPodLabel, mountpointRunnerRestartTimeout)
				waitForDaemonSetReady(ctx, f, csiDriverDaemonSetName+"-extra", csiNodePodLabel, csiNodeRestartTimeout)

				Expect(mountpointRunnersOn(ctx, f, nodeA)).To(HaveLen(2))
				Expect(getCSINodeLimits(ctx, f, nodeA, driverName)).To(Equal(3))
				Eventually(ctx, func(ctx context.Context) (string, error) {
					return e2epod.GetPodLogs(ctx, f.ClientSet, working.Namespace, working.Name, csiNodeContainerName)
				}).WithTimeout(90 * time.Second).WithPolling(5 * time.Second).Should(ContainSubstring("multiple running Mountpoint Runner Pods found"))
				// The new CSI node waits at the lock without ever holding it, so it never touches the node's mounts.
				waitingPod := nodePodOf(ctx, f, csiDriverDaemonSetName+"-extra", nodeA)
				var waiting string
				Eventually(ctx, func(ctx context.Context) (string, error) {
					var err error
					waiting, err = e2epod.GetPodLogs(ctx, f.ClientSet, waitingPod.Namespace, waitingPod.Name, csiNodeContainerName)
					return waiting, err
				}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(ContainSubstring("another CSI node on this node holds"))
				Expect(nodePodLogs(ctx, f, working)).To(ContainSubstring("nodelock: holding"))
				Expect(waiting).NotTo(ContainSubstring("nodelock: holding"))

				newPod, newPV := writerOnNode(ctx, f, config, pattern, nodeA)
				Expect(servingMountpointRunner(ctx, f, nodeA, newPV)).To(Equal(servedBy))
				checkWriteAndRead(ctx, f, running)
				checkWriteAndRead(ctx, f, newPod)
				expectNotRestarted(ctx, f, working)
			})

			It("hands node A to a waiting CSI node when the one working there goes", func(ctx context.Context) {
				running, _ := writerOnNode(ctx, f, config, pattern, nodeA)
				framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, nodePodOf(ctx, f, csiDriverDaemonSetName+"-first", nodeA)))
				// Either waiting CSI node can take the lock: extra, or the pod that replaces first's.
				Eventually(ctx, func(ctx context.Context) (int, error) {
					pods, err := podsOn(ctx, f, csiNodePodLabel, nodeA)
					holders := 0
					for _, pod := range pods {
						// The replacement may not have started yet, which has no logs.
						logs, err := e2epod.GetPodLogs(ctx, f.ClientSet, pod.Namespace, pod.Name, csiNodeContainerName)
						if err == nil && strings.Contains(logs, "nodelock: holding") {
							holders++
						}
					}
					return holders, err
				}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(Equal(1))

				// The new holder keeps using first's Mountpoint Runner, which serves the node's mounts.
				newPod, newPV := writerOnNode(ctx, f, config, pattern, nodeA)
				Expect(servingMountpointRunner(ctx, f, nodeA, newPV)).To(Equal(mountpointRunnerOf(ctx, f, mountpointRunnerDaemonSetName+"-first", nodeA)))
				checkWriteAndRead(ctx, f, running)
				checkWriteAndRead(ctx, f, newPod)
			})

			It("serves node A from one pair again once the second entry stops matching it", func(ctx context.Context) {
				running, _ := writerOnNode(ctx, f, config, pattern, nodeA)
				release.upgradeOnly(ctx, withAdditionalDaemonSets(release, notOn(nodeA), map[string]any{"first": first()}))
				Eventually(ctx, func(ctx context.Context) ([]v1.Pod, error) { return podsOn(ctx, f, csiNodePodLabel, nodeA) }).
					WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(HaveLen(1))
				Eventually(ctx, func(ctx context.Context) ([]v1.Pod, error) { return podsOn(ctx, f, mountpointRunnerPodLabel, nodeA) }).
					WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(HaveLen(1))
				Eventually(ctx, func(ctx context.Context) (*storagev1.CSINodeDriver, error) {
					return csiNodeDriver(ctx, f, nodeA, driverName)
				}).
					WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).ShouldNot(BeNil())

				newPod, _ := writerOnNode(ctx, f, config, pattern, nodeA)
				checkWriteAndRead(ctx, f, running)
				checkWriteAndRead(ctx, f, newPod)
			})
		})
	})
}

// withAdditionalDaemonSets returns the installed values with entries as additionalDaemonSets, and the default pair kept
// to nodes matching outside, a matchExpression, since no node may match two pairs.
func withAdditionalDaemonSets(r *driverRelease, outside map[string]any, entries map[string]any) map[string]any {
	terms := r.affinity["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"].([]any)
	var narrowed []any
	for _, term := range terms {
		exprs := slices.Clone(term.(map[string]any)["matchExpressions"].([]any))
		narrowed = append(narrowed, map[string]any{"matchExpressions": append(exprs, outside)})
	}
	node := map[string]any{}
	if installed, _ := r.installed["node"].(map[string]any); installed != nil {
		maps.Copy(node, installed)
	}
	node["affinity"] = map[string]any{"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{"nodeSelectorTerms": narrowed}}}
	mountpointRunner := map[string]any{}
	if installed, _ := r.installed["mountpointRunner"].(map[string]any); installed != nil {
		maps.Copy(mountpointRunner, installed)
	}
	mountpointRunner["maxVolumesPerNode"] = 5
	values := maps.Clone(r.installed)
	values["node"] = node
	values["mountpointRunner"] = mountpointRunner
	values["additionalDaemonSets"] = entries
	return values
}

// notOn matches every node but node.
func notOn(node string) map[string]any {
	return map[string]any{"key": "kubernetes.io/hostname", "operator": "NotIn", "values": []any{node}}
}

// expectOneMountpointRunnerPerNode checks each node runs one Mountpoint Runner, from daemonSetFor's DaemonSet, and advertises its limit label.
func expectOneMountpointRunnerPerNode(ctx context.Context, f *framework.Framework, driverName string, daemonSetFor func(node string) string) {
	GinkgoHelper()
	nodePods, err := f.ClientSet.CoreV1().Pods(csiDriverDaemonSetNamespace).List(ctx, metav1.ListOptions{LabelSelector: csiNodePodLabel})
	framework.ExpectNoError(err)
	for _, nodePod := range nodePods.Items {
		node := nodePod.Spec.NodeName
		mountpointRunners := mountpointRunnersOn(ctx, f, node)
		Expect(mountpointRunners).To(HaveLen(1), "Mountpoint Runner Pods on node %s", node)
		Expect(mountpointRunners[0].OwnerReferences[0].Name).To(Equal(daemonSetFor(node)), "the Mountpoint Runner on node %s", node)
		limit, err := strconv.Atoi(mountpointRunners[0].Labels[mountpointRunnerMaxVolumesLabel])
		framework.ExpectNoError(err, "the Mountpoint Runner on node %s has no %s label", node, mountpointRunnerMaxVolumesLabel)
		Expect(getCSINodeLimits(ctx, f, node, driverName)).To(Equal(limit), "the limit node %s advertises", node)
	}
}

// podsOn returns the driver pods matching label on node, with the error for Eventually to retry on.
func podsOn(ctx context.Context, f *framework.Framework, label, node string) ([]v1.Pod, error) {
	pods, err := f.ClientSet.CoreV1().Pods(csiDriverDaemonSetNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: label,
		FieldSelector: "spec.nodeName=" + node,
	})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// nodePodsOn returns the CSI node pods on node.
func nodePodsOn(ctx context.Context, f *framework.Framework, node string) []v1.Pod {
	GinkgoHelper()
	pods, err := podsOn(ctx, f, csiNodePodLabel, node)
	framework.ExpectNoError(err)
	return pods
}

// nodePodOf returns daemonSet's CSI node pod on node.
func nodePodOf(ctx context.Context, f *framework.Framework, daemonSet, node string) *v1.Pod {
	GinkgoHelper()
	for _, pod := range nodePodsOn(ctx, f, node) {
		if pod.OwnerReferences[0].Name == daemonSet {
			return &pod
		}
	}
	framework.Failf("no pod of %s on node %s", daemonSet, node)
	return nil
}

// mountpointRunnerOf returns the name of daemonSet's Mountpoint Runner Pod on node.
func mountpointRunnerOf(ctx context.Context, f *framework.Framework, daemonSet, node string) string {
	GinkgoHelper()
	for _, pod := range mountpointRunnersOn(ctx, f, node) {
		if pod.OwnerReferences[0].Name == daemonSet {
			return pod.Name
		}
	}
	framework.Failf("no pod of %s on node %s", daemonSet, node)
	return ""
}

// nodePodLogs returns the logs of the CSI node pod's s3-plugin container.
func nodePodLogs(ctx context.Context, f *framework.Framework, pod *v1.Pod) string {
	GinkgoHelper()
	logs, err := e2epod.GetPodLogs(ctx, f.ClientSet, pod.Namespace, pod.Name, csiNodeContainerName)
	framework.ExpectNoError(err)
	return logs
}

// expectNotRestarted checks that pod still runs, with none of its containers restarted since pod was read.
func expectNotRestarted(ctx context.Context, f *framework.Framework, pod *v1.Pod) {
	GinkgoHelper()
	now, err := f.ClientSet.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err, "pod %s is gone", pod.Name)
	for i, status := range now.Status.ContainerStatuses {
		Expect(status.RestartCount).To(Equal(pod.Status.ContainerStatuses[i].RestartCount), "container %s of %s restarted", status.Name, pod.Name)
	}
}

// mountpointRunnersOn returns the Mountpoint Runner Pods on node.
func mountpointRunnersOn(ctx context.Context, f *framework.Framework, node string) []v1.Pod {
	GinkgoHelper()
	pods, err := f.ClientSet.CoreV1().Pods(csiDriverDaemonSetNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: mountpointRunnerPodLabel,
		FieldSelector: "spec.nodeName=" + node,
	})
	framework.ExpectNoError(err)
	return pods.Items
}

// otherNode returns a node with a node pod other than node.
func otherNode(ctx context.Context, f *framework.Framework, node string) string {
	GinkgoHelper()
	pods, err := f.ClientSet.CoreV1().Pods(csiDriverDaemonSetNamespace).List(ctx, metav1.ListOptions{LabelSelector: csiNodePodLabel})
	framework.ExpectNoError(err)
	for _, pod := range pods.Items {
		if pod.Spec.NodeName != node {
			return pod.Spec.NodeName
		}
	}
	Fail("no node pod on a node other than " + node)
	return ""
}

// writerOnNode creates a volume and a workload using it on node, registers their cleanup, and returns the workload and its PV's name.
func writerOnNode(ctx context.Context, f *framework.Framework, config *storageframework.PerTestConfig,
	pattern storageframework.TestPattern, node string) (*v1.Pod, string) {
	GinkgoHelper()
	vol := createVolumeResourceWithMountOptions(ctx, config, pattern, nil)
	DeferCleanup(vol.CleanupResource)
	pod := createPodOnNode(ctx, f, node, vol)[0]
	DeferCleanup(func(ctx context.Context) error { return e2epod.DeletePodWithWait(ctx, f.ClientSet, pod) })
	return pod, vol.Pv.Name
}

// checkWriteAndRead writes a file through the workload's volume and reads it back.
func checkWriteAndRead(ctx context.Context, f *framework.Framework, pod *v1.Pod) {
	GinkgoHelper()
	path := filepath.Join(e2epod.VolumeMountPath1, "mixed-fleet.txt")
	seed := time.Now().UTC().UnixNano()
	checkWriteToPathSucceed(ctx, f, pod, path, 1024, seed)
	checkReadFromPathSucceed(ctx, f, pod, path, 1024, seed)
}

// servingMountpointRunner returns the Mountpoint Runner Pod on node that received the mount request for pvName.
func servingMountpointRunner(ctx context.Context, f *framework.Framework, node, pvName string) string {
	GinkgoHelper()
	var served []string
	for _, mountpointRunner := range mountpointRunnersOn(ctx, f, node) {
		logs, err := e2epod.GetPodLogs(ctx, f.ClientSet, mountpointRunner.Namespace, mountpointRunner.Name, mountpointRunnerContainerName)
		framework.ExpectNoError(err)
		if strings.Contains(logs, "["+pvName+"] Received mount request") {
			served = append(served, mountpointRunner.Name)
		}
	}
	Expect(served).To(HaveLen(1), "Mountpoint Runner Pods on node %s that received %s", node, pvName)
	return served[0]
}
