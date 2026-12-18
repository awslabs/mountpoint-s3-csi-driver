package custom_testsuites

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mountoptions"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"
	"k8s.io/utils/ptr"

	"github.com/awslabs/mountpoint-s3-csi-driver/tests/e2e-kubernetes/s3client"
)

const (
	// Where the chart mounts the Mountpoint Runner's cache volume; spelled out as the contract between the chart's volumeMounts and `--cache`.
	cacheMountPath = "/cache"
	// The directory Mountpoint creates inside the `--cache` directory it is given.
	mountpointCacheDirName = "mountpoint-cache"

	// The maxVolumesPerNode every row installs, the chart's default; equalSplit divides the cache volume and memory request by it.
	defaultMaxVolumesPerNode = 4

	// One 1 KiB file is enough to prove the cache served a read.
	cachedFileName = "cached.txt"
	ioFileSize     = 1024
)

// cacheEnabledAttributes is the v3 opt-in: whichever cache the node's Mountpoint Runner Pod has.
var cacheEnabledAttributes = map[string]string{"cache": "enabled"}

// clusterPrerequisite is something a cache configuration needs from the cluster, and doubles as the skip message.
type clusterPrerequisite string

const (
	requiresEBSCSIDriver clusterPrerequisite = "the EBS CSI driver is not installed," +
		" so an ephemeral cache volume cannot be provisioned"
	requiresLocalNVMe clusterPrerequisite = "no node is labelled " + localNVMeNodeLabel + "=true," +
		" so there is no instance-store disk for StorageClass " + nvmeCacheStorageClassName
)

// cacheVolume is one node cache configuration and everything that differs by cache type, so the specs read the same for all.
type cacheVolume struct {
	// name completes "with <name>" in the container description.
	name string
	// helm is the mountpointRunner.cache block that creates this volume.
	helm map[string]any
	// runsExpressSpec adds the local plus Express spec; no code of ours differs by cache type there, so one row runs it.
	runsExpressSpec bool

	// nodeSelector keeps the driver and the workloads to the nodes this cache can exist on; nil is every node.
	nodeSelector map[string]string
	requires     clusterPrerequisite
}

// Fixed, not from f.UniqueName: in an Ordered container that names the first spec's namespace, deleted long before this class.
const daemonsetCacheStorageClassName = "s3-csi-e2e-daemonset-cache-sc"

// The StorageClass a local-volume provisioner must serve from the instance-store disk of each labelled node.
const nvmeCacheStorageClassName = "nvme-ssd"

// The label a node with an instance-store disk must carry for the NVMe row to run.
const localNVMeNodeLabel = "s3.csi.aws.com/local-nvme"

var cacheVolumes = []cacheVolume{
	{
		name: "an emptyDir cache on the node's disk",
		helm: map[string]any{"emptyDir": map[string]any{"medium": "", "sizeLimit": "128Mi"}, "limitStrategy": "equalSplit"},
		// Only context to run express test to save time; we can rename this later so more tests only run in disk cache if tests are taking too long.
		runsExpressSpec: true,
	},
	{
		name: "an emptyDir cache on tmpfs",
		helm: map[string]any{"emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "128Mi"}, "limitStrategy": "equalSplit"},
	},
	{
		// 1Gi is the smallest gp3 volume.
		name: "an ephemeral cache on an EBS volume",
		helm: map[string]any{
			"ephemeral":     map[string]any{"storageClassName": daemonsetCacheStorageClassName, "resourceRequests": "1024Mi"},
			"limitStrategy": "equalSplit",
		},
		requires: requiresEBSCSIDriver,
	},
	{
		// ! IMPORTANT: This case does NOT currently run in CI, which has no node with an instance-store disk. To run it, deploy a node
		// labelled `s3.csi.aws.com/local-nvme=true` with a local-volume provisioner serving StorageClass `nvme-ssd` (e.g. on a dev cluster).
		// Same `ephemeral` type as above but from an instance-store disk, which the driver does not distinguish: this asserts the
		// documented instance-store path caches like any ephemeral volume.
		name: "an ephemeral cache on an NVMe instance store",
		helm: map[string]any{
			"ephemeral":     map[string]any{"storageClassName": nvmeCacheStorageClassName, "resourceRequests": "10240Mi"},
			"limitStrategy": "equalSplit",
		},
		// A Mountpoint Runner on a node without a free disk stays Pending, so only labelled nodes run the driver and the workloads.
		nodeSelector: map[string]string{localNVMeNodeLabel: "true"},
		requires:     requiresLocalNVMe,
	},
}

type s3CSIDaemonsetCacheTestSuite struct {
	tsInfo storageframework.TestSuiteInfo
}

func InitS3CSIDaemonsetCacheTestSuite() storageframework.TestSuite {
	return &s3CSIDaemonsetCacheTestSuite{
		tsInfo: storageframework.TestSuiteInfo{
			Name:         "daemonset-cache",
			TestPatterns: []storageframework.TestPattern{storageframework.DefaultFsPreprovisionedPV},
		},
	}
}

func (t *s3CSIDaemonsetCacheTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *s3CSIDaemonsetCacheTestSuite) SkipUnsupportedTests(_ storageframework.TestDriver, _ storageframework.TestPattern) {
}

func (t *s3CSIDaemonsetCacheTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {
	f := framework.NewFrameworkWithCustomTimeouts(NamespacePrefix+"daemonset-cache", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityLevel = admissionapi.LevelBaseline

	// Serial and Ordered: each cache type reinstalls the Mountpoint Runner, which restarts every Mountpoint on every node.
	// ContinueOnFailure, so a failed spec does not skip the cache types after it (a failed BeforeAll still does).
	Describe("Local cache on the Mountpoint Runner DaemonSet", Ordered, ContinueOnFailure, Serial, func() {
		var (
			config  *storageframework.PerTestConfig
			release *driverRelease
		)

		BeforeAll(func(ctx context.Context) {
			// Registered before the restore, so cleanup (LIFO) removes it last, after the restore has removed the cache PVCs using it.
			createEBSCacheSC(ctx, teardownSafeFramework(f), daemonsetCacheStorageClassName)
			release = setUpDriverRelease(ctx, f)
		})

		BeforeEach(func(ctx context.Context) {
			config = driver.PrepareTest(ctx, f)
		})

		for _, tc := range cacheVolumes {
			// BeforeAll, not BeforeEach: one reconfiguration replaces every Mountpoint Runner Pod, so per spec would multiply the rollouts by the specs in a row.
			Context("with "+tc.name, func() {
				var provided bool
				BeforeAll(func(ctx context.Context) {
					if provided = clusterProvides(ctx, f, tc.requires); provided {
						release.upgrade(ctx, f, withMountpointRunnerCache(release, tc.helm, tc.nodeSelector))
					}
				})

				// Not a Skip in BeforeAll: when that skips the last selected specs, Ginkgo runs the restore during a later spec or never.
				BeforeEach(func() {
					if !provided {
						Skip(string(tc.requires))
					}
				})

				It("serves a repeated read from a cache directory only the mount's UID can open", func(ctx context.Context) {
					// Note: the workload runs as root; a non-root one sees files owned by --uid/--gid, which the cache does not change.
					// Without an indefinite TTL Mountpoint re-checks S3 after 60s and the post-delete read could fail.
					m := mountCachedVolume(ctx, f, config, pattern, tc.nodeSelector, []string{"metadata-ttl indefinite"})

					By("Writing a file and reading it back until Mountpoint has cached its block")
					path := filepath.Join(e2epod.VolumeMountPath1, cachedFileName)
					seed := time.Now().UTC().UnixNano()
					checkWriteToPathSucceed(ctx, f, m.pod, path, ioFileSize, seed)
					waitAndAssertMountpointCachedBlocks(ctx, f, m, path)

					By("Checking /cache belongs to root and the PV's directory to the mount's UID alone")
					stat, stderr, err := execInMountpointRunnerPod(ctx, f, m.node, "stat -c '%n %a %u %g' "+cacheMountPath+" "+m.cacheDir)
					framework.ExpectNoError(err, "stat in the Mountpoint Runner on node %s: %s", m.node, stderr)
					Expect(strings.TrimSpace(stat)).To(Equal(fmt.Sprintf("%s 711 0 0\n%s 700 %d %d", cacheMountPath, m.cacheDir, m.uid, m.uid)))

					// The Mountpoint Runner holds CAP_DAC_OVERRIDE to remove cache directories, so use another UID to simulate a different mount's Mountpoint
					By("Confirming another UID cannot read inside the PV's cache or credential directory")
					otherUID := m.uid + 1
					for _, dir := range []string{m.cacheDir, filepath.Join("/comm", mountoptions.VolumeKey(m.vol.Pv.Name))} {
						out, stderr, err := execInMountpointRunnerPod(ctx, f, m.node,
							fmt.Sprintf("setpriv --reuid=%d --regid=%d --clear-groups ls %s", otherUID, otherUID, dir))
						Expect(err).To(HaveOccurred(), "UID %d listed %s: %q", otherUID, dir, out)
						Expect(stderr).To(ContainSubstring("Permission denied"),
							"UID %d must be refused by the kernel on %s, but the failure was: %q", otherUID, dir, stderr)
					}

					By("Deleting the object from S3, so the next read can only be served by the cache")
					deleteObjectFromS3(ctx, bucketNameFromVolumeResource(m.vol), cachedFileName)
					checkReadFromPathSucceed(ctx, f, m.pod, path, ioFileSize, seed)
				})

				if tc.runsExpressSpec {
					It("serves a read from Express once the local cache is emptied, and from the local cache once Express is", func(ctx context.Context) {
						client := s3client.New()
						expressBucket, deleteExpressBucket := client.CreateDirectoryBucket(ctx)
						DeferCleanup(deleteExpressBucket)
						m := mountCachedVolume(ctx, f, config, pattern, tc.nodeSelector,
							[]string{"metadata-ttl indefinite", "cache-xz " + expressBucket})

						By("Writing a file and reading it back until both caches hold its block")
						path := filepath.Join(e2epod.VolumeMountPath1, cachedFileName)
						seed := time.Now().UTC().UnixNano()
						checkWriteToPathSucceed(ctx, f, m.pod, path, ioFileSize, seed)
						waitAndAssertMountpointCachedBlocks(ctx, f, m, path)
						waitAndAssertExpressCachedBlocks(ctx, expressBucket)
						deleteObjectFromS3(ctx, bucketNameFromVolumeResource(m.vol), cachedFileName)

						By("Emptying the local cache, so only Express can serve the read")
						rm := asMountUID(m, fmt.Sprintf("sh -c 'rm -rf %s/*'", filepath.Join(m.cacheDir, mountpointCacheDirName)))
						_, stderr, err := execInMountpointRunnerPod(ctx, f, m.node, rm)
						framework.ExpectNoError(err, "%s: %s", rm, stderr)
						checkReadFromPathSucceed(ctx, f, m.pod, path, ioFileSize, seed)
						// Mountpoint copies a block it got from Express into the local cache.
						waitAndAssertMountpointCachedBlocks(ctx, f, m, path)

						By("Emptying Express, so only the local cache can serve the read")
						framework.ExpectNoError(client.WipeoutBucket(ctx, expressBucket))
						checkReadFromPathSucceed(ctx, f, m.pod, path, ioFileSize, seed)
					})
				}

				It("grants the Mountpoint Runner only SETUID, SETGID, KILL, CHOWN, DAC_OVERRIDE and FOWNER, and its Mountpoint none", func(ctx context.Context) {
					By("Checking the Mountpoint Runner holds only SETUID, SETGID, KILL, CHOWN, DAC_OVERRIDE and FOWNER")
					expectMountpointRunnerCapabilities(ctx, f, capSetuid|capSetgid|capKill|capChown|capDACOverride|capFowner)

					m := mountCachedVolume(ctx, f, config, pattern, tc.nodeSelector, nil)
					By("Checking Mountpoint holds no capabilities, though the Mountpoint Runner holds CAP_DAC_OVERRIDE and CAP_FOWNER")
					c := mountpointProcessRunningAs(ctx, f, m.node, m.uid)
					Expect([]string{c.capPrm, c.capEff, c.capAmb}).To(Equal([]string{"0000000000000000", "0000000000000000", "0000000000000000"}),
						"Mountpoint pid %s must hold no permitted, effective or ambient capabilities", c.pid)
				})

				It("uses the correct cache volume, and gives the mount an equal share of it and of the memory a tmpfs cache leaves", func(ctx context.Context) {
					m := mountCachedVolume(ctx, f, config, pattern, tc.nodeSelector, nil)
					mountpointRunner, err := podOnNode(ctx, f, mountpointRunnerPodLabel, m.node)
					framework.ExpectNoError(err)
					mountpointRunnerArgs := mountpointRunner.Spec.Containers[0].Args
					// The argv carries --cache-medium, not the volume, so only the pod spec shows the chart rendered the row's cache type.
					var cacheVol v1.Volume
					Expect(mountpointRunner.Spec.Volumes).To(ContainElement(HaveField("Name", "cache"), &cacheVol))
					if emptyDir, ok := tc.helm["emptyDir"].(map[string]any); ok {
						Expect(cacheVol.EmptyDir).To(HaveField("Medium", v1.StorageMedium(emptyDir["medium"].(string))))
					} else {
						Expect(cacheVol.Ephemeral).NotTo(BeNil(), "the Mountpoint Runner has no ephemeral cache volume: %+v", cacheVol)
					}
					requestMiB := mountpointRunner.Spec.Containers[0].Resources.Requests.Memory().Value() / (1024 * 1024)
					maxCacheSizeMiB, memoryTargetMiB := equalSplitShares(tc.helm, requestMiB)

					// The Mountpoint Runner computes both after s3-csi-node sent the options, so Mountpoint's argv is the only place to read them.
					By("Reading the arguments the Mountpoint Runner started this mount's Mountpoint with")
					args := mountpointArgs(ctx, f, m)
					Expect(args).To(ContainElement(fmt.Sprintf("--max-cache-size=%d", maxCacheSizeMiB)))
					Expect(args).To(ContainElement(fmt.Sprintf("--memory-target=%d", memoryTargetMiB)),
						"from a %d MiB memory request and cache %v, from a Mountpoint Runner running with %v", requestMiB, tc.helm, mountpointRunnerArgs)
				})

				It("removes the PV's cache directory when its last consumer unmounts", func(ctx context.Context) {
					m := mountCachedVolume(ctx, f, config, pattern, tc.nodeSelector, nil)
					Expect(cacheDirExists(ctx, f, m)).To(BeTrue(), "the Mountpoint Runner created no %s on node %s", m.cacheDir, m.node)

					By("Deleting the workload, which stops its Mountpoint")
					framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, m.pod))
					waitAndAssertCacheDirReclaimed(ctx, f, m)
				})

				It("reclaims a killed Mountpoint's cache directory while its workload still runs", func(ctx context.Context) {
					m := mountCachedVolume(ctx, f, config, pattern, tc.nodeSelector, nil)

					// Mountpoint's own mountpoint-cache already makes the directory non-empty; a cached block makes it what a crash leaves.
					By("Writing a file and reading it back until Mountpoint has cached its block")
					path := filepath.Join(e2epod.VolumeMountPath1, cachedFileName)
					checkWriteToPathSucceed(ctx, f, m.pod, path, ioFileSize, time.Now().UTC().UnixNano())
					waitAndAssertMountpointCachedBlocks(ctx, f, m, path)

					// Only the file's owner, the directory's owner or CAP_FOWNER may unlink inside a sticky directory.
					By("Making a sticky subdirectory with a file in it, as the mount's UID")
					sticky := filepath.Join(m.cacheDir, "sticky")
					plant := asMountUID(m, fmt.Sprintf("sh -c 'mkdir %[1]s && chmod 1700 %[1]s && : > %[1]s/f'", sticky))
					_, stderr, err := execInMountpointRunnerPod(ctx, f, m.node, plant)
					framework.ExpectNoError(err, "%s: %s", plant, stderr)

					// SIGKILL, not SIGTERM: a clean exit wipes its own cache, leaving an empty directory to remove.
					By("Killing this mount's Mountpoint")
					pid := mountpointProcessRunningAs(ctx, f, m.node, m.uid).pid
					_, stderr, err = execInMountpointRunnerPod(ctx, f, m.node, "kill -9 "+pid)
					framework.ExpectNoError(err, "killing Mountpoint pid %s: %s", pid, stderr)

					// The workload stays, so nothing calls NodeUnpublishVolume: only the Mountpoint Runner, seeing Mountpoint exit, removes the directory.
					By("Waiting for the Mountpoint Runner to remove the dead Mountpoint's cache directory")
					waitAndAssertCacheDirReclaimed(ctx, f, m)
				})

				It("serves a PV that does not ask for a cache without a cache directory or --cache", func(ctx context.Context) {
					vol := createVolumeResourceWithAttributes(ctx, config, pattern, nil, nil)
					pod, err := createPod(ctx, f.ClientSet, f.Namespace.Name,
						e2epod.MakePod(f.Namespace.Name, tc.nodeSelector, []*v1.PersistentVolumeClaim{vol.Pvc}, admissionapi.LevelBaseline, ""))
					framework.ExpectNoError(err)
					DeferCleanup(func(ctx context.Context) error { return e2epod.DeletePodWithWait(ctx, f.ClientSet, pod) })
					uid := statPath(ctx, f, pod.Spec.NodeName, filepath.Join(commDirHostPath(ctx, f, pod.Spec.NodeName), mountoptions.VolumeKey(vol.Pv.Name))).uid
					m := cachedMount{vol: vol, pod: pod, node: pod.Spec.NodeName, uid: uid,
						cacheDir: filepath.Join(cacheMountPath, fmt.Sprintf("uid-%d", uid))}

					By("Checking Mountpoint runs without --cache, and the Mountpoint Runner made no cache directory for it")
					Expect(mountpointArgs(ctx, f, m)).NotTo(ContainElement(HavePrefix("--cache")))
					Expect(cacheDirExists(ctx, f, m)).To(BeFalse(), "the Mountpoint Runner created %s for a PV that does not cache", m.cacheDir)

					By("Writing and reading a file through the uncached mount")
					path := filepath.Join(e2epod.VolumeMountPath1, cachedFileName)
					seed := time.Now().UTC().UnixNano()
					checkWriteToPathSucceed(ctx, f, m.pod, path, ioFileSize, seed)
					checkReadFromPathSucceed(ctx, f, m.pod, path, ioFileSize, seed)
				})
			})
		}

		Context("with the none strategy", func() {
			BeforeAll(func(ctx context.Context) {
				release.upgrade(ctx, f, withMountpointRunnerCache(release, map[string]any{
					"emptyDir": map[string]any{"medium": "", "sizeLimit": "128Mi"}, "limitStrategy": "none"}, nil))
			})

			It("passes the PV's max-cache-size to Mountpoint unchanged", func(ctx context.Context) {
				m := mountCachedVolume(ctx, f, config, pattern, nil, []string{"max-cache-size 50"})
				Expect(mountpointArgs(ctx, f, m)).To(ContainElement("--max-cache-size=50"))
			})
		})

		// Last: it is the negative case and the cheapest reconfiguration, so it sits closest to the restore.
		Context("with no cache volume, as a default install has", func() {
			BeforeAll(func(ctx context.Context) {
				release.upgrade(ctx, f, withMountpointRunnerCache(release, nil, nil))
			})

			It("rejects a PV that asks for a cache, naming the Helm value that turns one on", func(ctx context.Context) {
				vol := createVolumeResourceWithAttributes(ctx, config, pattern, cacheEnabledAttributes, nil)

				// Not pinned to a node: every Mountpoint Runner has the same spec.
				By("Creating a workload whose PV asks for a cache anyway")
				pod := e2epod.MakePod(f.Namespace.Name, nil, []*v1.PersistentVolumeClaim{vol.Pvc}, admissionapi.LevelBaseline, "")
				pod, err := createPodWithoutWaiting(ctx, f.ClientSet, f.Namespace.Name, pod)
				framework.ExpectNoError(err)
				DeferCleanup(func(ctx context.Context) error { return e2epod.DeletePodWithWait(ctx, f.ClientSet, pod) })

				By("Waiting for a FailedMount event that names the Helm value to add")
				assertPodFailsToMount(ctx, f, pod, "mountpointRunner.cache")
			})

			It("grants the Mountpoint Runner only SETUID, SETGID and KILL", func(ctx context.Context) {
				By("Checking the Mountpoint Runner holds only SETUID, SETGID and KILL")
				expectMountpointRunnerCapabilities(ctx, f, capSetuid|capSetgid|capKill)
			})
		})
	})
}

// clusterProvides reports whether the cluster can host a cache configuration with this prerequisite.
func clusterProvides(ctx context.Context, f *framework.Framework, req clusterPrerequisite) bool {
	GinkgoHelper()
	switch req {
	case requiresEBSCSIDriver:
		// ebsCSIDriverDaemonSet looks for `ebs-csi-node` in kube-system, so this skips on ROSA, where OpenShift names and places it elsewhere.
		return ebsCSIDriverDaemonSet(ctx, f) != nil
	case requiresLocalNVMe:
		nodes, err := f.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: localNVMeNodeLabel + "=true"})
		framework.ExpectNoError(err, "listing nodes labelled %s", localNVMeNodeLabel)
		return len(nodes.Items) > 0
	}
	return true
}

// withMountpointRunnerCache returns the installed values with the default Mountpoint Runner carrying cache (nil: none) and
// defaultMaxVolumesPerNode, and both driver DaemonSets on nodeSelector's nodes only (nil: every node).
func withMountpointRunnerCache(r *driverRelease, cache map[string]any, nodeSelector map[string]string) map[string]any {
	mountpointRunner := map[string]any{}
	if installed, _ := r.installed["mountpointRunner"].(map[string]any); installed != nil {
		maps.Copy(mountpointRunner, installed)
	}
	// The chart reads the key's presence, not its value, as asking for a cache.
	delete(mountpointRunner, "cache")
	if cache != nil {
		mountpointRunner["cache"] = cache
	}
	mountpointRunner["maxVolumesPerNode"] = defaultMaxVolumesPerNode

	// Placement as s3-csi-node had it at setup, narrowed to nodeSelector's nodes. Both DaemonSets read node.nodeSelector.
	installedNode, _ := r.installed["node"].(map[string]any)
	node := map[string]any{}
	maps.Copy(node, installedNode)
	node["affinity"] = r.affinity
	selector := map[string]any{}
	for k, v := range nodeSelector {
		selector[k] = v
	}
	node["nodeSelector"] = selector

	values := maps.Clone(r.installed)
	values["mountpointRunner"] = mountpointRunner
	values["node"] = node
	return values
}

// cachedMount is a workload using a PV that asks for the cache, and where its Mountpoint caches.
type cachedMount struct {
	vol  *storageframework.VolumeResource
	pod  *v1.Pod
	node string
	// uid is the UID the mount's Mountpoint runs as, and cacheDir the directory in the Mountpoint Runner Pod named for it.
	uid      int
	cacheDir string
}

// mountCachedVolume creates a PV that asks for the cache and one workload using it, and registers their cleanup.
func mountCachedVolume(ctx context.Context, f *framework.Framework, config *storageframework.PerTestConfig,
	pattern storageframework.TestPattern, nodeSelector map[string]string, mountOptions []string) cachedMount {
	GinkgoHelper()
	vol := createVolumeResourceWithAttributes(ctx, config, pattern, cacheEnabledAttributes, mountOptions)
	pod, err := createPod(ctx, f.ClientSet, f.Namespace.Name,
		e2epod.MakePod(f.Namespace.Name, nodeSelector, []*v1.PersistentVolumeClaim{vol.Pvc}, admissionapi.LevelBaseline, ""))
	framework.ExpectNoError(err)
	DeferCleanup(func(ctx context.Context) error { return e2epod.DeletePodWithWait(ctx, f.ClientSet, pod) })
	// s3-csi-node chowns the mount's credential directory to the UID it allocated, so the UID does not come from the Mountpoint Runner.
	uid := statPath(ctx, f, pod.Spec.NodeName, filepath.Join(commDirHostPath(ctx, f, pod.Spec.NodeName), mountoptions.VolumeKey(vol.Pv.Name))).uid
	return cachedMount{vol: vol, pod: pod, node: pod.Spec.NodeName, uid: uid,
		cacheDir: filepath.Join(cacheMountPath, fmt.Sprintf("uid-%d", uid))}
}

// createVolumeResourceWithAttributes creates a PV with these volumeAttributes (nil: no cache opt-in) and registers its cleanup.
func createVolumeResourceWithAttributes(ctx context.Context, config *storageframework.PerTestConfig, pattern storageframework.TestPattern,
	attrs map[string]string, mountOptions []string) *storageframework.VolumeResource {
	GinkgoHelper()
	vol := createVolumeResourceWithMountOptions(contextWithVolumeAttributes(ctx, attrs), config, pattern, mountOptions)
	DeferCleanup(vol.CleanupResource)
	return vol
}

// waitAndAssertMountpointCachedBlocks reads path through the mount until Mountpoint has cached a block of it.
func waitAndAssertMountpointCachedBlocks(ctx context.Context, f *framework.Framework, m cachedMount, path string) {
	GinkgoHelper()
	// Mountpoint writes a block after the read returns, under a dot-name it then renames, and `ls` without `-a` lists no dot-names.
	listing := asMountUID(m, "ls -lR "+filepath.Join(m.cacheDir, mountpointCacheDirName))
	Eventually(ctx, func(ctx context.Context) (bool, error) {
		if _, stderr, err := e2epod.ExecShellInPodWithFullOutput(ctx, f, m.pod.Name, "cat "+path+" > /dev/null"); err != nil {
			return false, fmt.Errorf("reading %s: %w (stderr: %s)", path, err, stderr)
		}
		stdout, stderr, err := execInMountpointRunnerPod(ctx, f, m.node, listing)
		if err != nil {
			return false, fmt.Errorf("%s: %w (stderr: %s)", listing, err, stderr)
		}
		// `ls -l` starts a regular file's line with "-".
		return slices.ContainsFunc(strings.Split(stdout, "\n"), func(line string) bool { return strings.HasPrefix(line, "-") }), nil
	}).WithTimeout(time.Minute).WithPolling(2*time.Second).Should(BeTrue(), "Mountpoint cached no block under %s", m.cacheDir)
}

// asMountUID wraps cmd to run as the mount's UID, the only one that can look inside its cache directory besides the Mountpoint Runner.
func asMountUID(m cachedMount, cmd string) string {
	return fmt.Sprintf("setpriv --reuid=%d --regid=%d --clear-groups %s", m.uid, m.uid, cmd)
}

// waitAndAssertExpressCachedBlocks waits for Mountpoint to put a block in the Express bucket, which it does after the read returns.
func waitAndAssertExpressCachedBlocks(ctx context.Context, bucket string) {
	GinkgoHelper()
	client := s3.NewFromConfig(awsConfig(ctx))
	Eventually(ctx, func(ctx context.Context) (int32, error) {
		out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
		if err != nil {
			return 0, err
		}
		return aws.ToInt32(out.KeyCount), nil
	}).WithTimeout(time.Minute).WithPolling(2*time.Second).Should(BeNumerically(">", 0), "Mountpoint cached no block in %s", bucket)
}

// Capability bits, as /proc/<pid>/status masks them (linux/capability.h).
const (
	capChown       = 1 << 0
	capDACOverride = 1 << 1
	capFowner      = 1 << 3
	capKill        = 1 << 5
	capSetgid      = 1 << 6
	capSetuid      = 1 << 7
)

// expectMountpointRunnerCapabilities checks that every Mountpoint Runner, PID 1 of its container, holds exactly the want capabilities.
func expectMountpointRunnerCapabilities(ctx context.Context, f *framework.Framework, want uint64) {
	GinkgoHelper()
	pods, err := f.ClientSet.CoreV1().Pods(csiDriverDaemonSetNamespace).List(ctx, metav1.ListOptions{LabelSelector: mountpointRunnerPodLabel})
	framework.ExpectNoError(err)
	Expect(pods.Items).NotTo(BeEmpty())
	for _, pod := range pods.Items {
		out, stderr, err := execInMountpointRunnerPod(ctx, f, pod.Spec.NodeName, "grep '^CapEff:' /proc/1/status")
		framework.ExpectNoError(err, "reading the Mountpoint Runner's capabilities on %s: %s", pod.Spec.NodeName, stderr)
		fields := strings.Fields(out)
		Expect(fields).To(HaveLen(2), "unexpected CapEff line from the Mountpoint Runner on %s: %q", pod.Spec.NodeName, out)
		Expect(fields[1]).To(Equal(fmt.Sprintf("%016x", want)), "the Mountpoint Runner on %s holds other capabilities than expected", pod.Spec.NodeName)
	}
}

// equalSplitShares returns the --max-cache-size and --memory-target equalSplit gives each mount for this cache block.
func equalSplitShares(cache map[string]any, memoryRequestMiB int64) (maxCacheSizeMiB, memoryTargetMiB int64) {
	var size resource.Quantity
	var tmpfsMiB int64
	if emptyDir, ok := cache["emptyDir"].(map[string]any); ok {
		size = resource.MustParse(emptyDir["sizeLimit"].(string))
		if emptyDir["medium"] == "Memory" {
			// A tmpfs cache is charged to the Mountpoint Runner's memory, so equalSplit leaves it out of the memory share.
			tmpfsMiB = size.Value() / (1024 * 1024)
		}
	} else {
		size = resource.MustParse(cache["ephemeral"].(map[string]any)["resourceRequests"].(string))
	}
	// 95% of the cache volume, and the memory request less 64 MiB for the Mountpoint Runner and any tmpfs, each divided by maxVolumesPerNode.
	return size.Value() * 95 / 100 / defaultMaxVolumesPerNode / (1024 * 1024),
		(memoryRequestMiB - tmpfsMiB - 64) / defaultMaxVolumesPerNode
}

// mountpointArgs returns the arguments the Mountpoint Runner started the mount's Mountpoint with.
func mountpointArgs(ctx context.Context, f *framework.Framework, m cachedMount) []string {
	GinkgoHelper()
	pid := mountpointProcessRunningAs(ctx, f, m.node, m.uid).pid
	cmdline, stderr, err := execInMountpointRunnerPod(ctx, f, m.node, "cat /proc/"+pid+"/cmdline")
	framework.ExpectNoError(err, "reading the arguments of Mountpoint pid %s: %s", pid, stderr)
	return strings.Split(strings.TrimSuffix(cmdline, "\x00"), "\x00")
}

// cacheDirExists reports whether the PV's cache directory exists; its command always exits 0, so a failed exec never
// reads as absent.
func cacheDirExists(ctx context.Context, f *framework.Framework, m cachedMount) (bool, error) {
	cmd := fmt.Sprintf("if [ -e %s ]; then echo present; else echo absent; fi", m.cacheDir)
	stdout, stderr, err := execInMountpointRunnerPod(ctx, f, m.node, cmd)
	if err != nil {
		return false, fmt.Errorf("%s on node %s: %w (stderr: %s)", cmd, m.node, err, stderr)
	}
	return strings.TrimSpace(stdout) == "present", nil
}

// waitAndAssertCacheDirReclaimed waits for the Mountpoint Runner to remove the PV's cache directory, which it does once the mount's
// Mountpoint exits, so possibly after NodeUnpublishVolume has returned.
func waitAndAssertCacheDirReclaimed(ctx context.Context, f *framework.Framework, m cachedMount) {
	GinkgoHelper()
	Eventually(ctx, func(ctx context.Context) (bool, error) { return cacheDirExists(ctx, f, m) }).
		WithTimeout(time.Minute).WithPolling(2*time.Second).Should(BeFalse(), "%s outlived its Mountpoint", m.cacheDir)
}

// deleteObjectFromS3 deletes an object from given bucket by using S3 SDK.
// This is useful to create some side-effects by bypassing Mountpoint.
func deleteObjectFromS3(ctx context.Context, bucket string, key string) {
	client := s3.NewFromConfig(awsConfig(ctx))
	_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	framework.ExpectNoError(err)
}

// createEBSCacheSC creates a StorageClass to provision an EBS volume as local-cache.
// It automatically cleans up SC after the test-case.
func createEBSCacheSC(ctx context.Context, f *framework.Framework, scName string) string {
	sc := &storagev1.StorageClass{
		Name:              scName,
		Provisioner:       "ebs.csi.aws.com",
		VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer),
		ReclaimPolicy:     ptr.To(v1.PersistentVolumeReclaimDelete),
		Parameters: map[string]string{
			"encrypted": "true",
		},
	}

	framework.Logf("Creating StorageClass %s with EBS CSI Driver provisioner", scName)
	// A fixed name can meet one leaked by an interrupted run.
	_, err := f.ClientSet.StorageV1().StorageClasses().Create(ctx, sc, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		framework.ExpectNoError(err, "Failed to create StorageClass for cache")
	}

	DeferCleanup(func(ctx context.Context) {
		framework.Logf("Deleting StorageClass %s", scName)
		err := f.ClientSet.StorageV1().StorageClasses().Delete(ctx, scName, metav1.DeleteOptions{})
		framework.ExpectNoError(err, "Failed to delete StorageClass for cache")
	})

	return scName
}

// ebsCSIDriverDaemonSet returns the DaemonSet of EBS CSI Driver if its installed in the cluster.
func ebsCSIDriverDaemonSet(ctx context.Context, f *framework.Framework) *appsv1.DaemonSet {
	client := f.ClientSet.AppsV1().DaemonSets(csiDriverDaemonSetNamespace)
	ds, err := client.Get(ctx, "ebs-csi-node", metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return ds
}

// Could add later:
//   - the PV's `max-cache-size` being ignored, by asking for a larger one in the equal-share spec.
//   - an uncached PV on a no-cache install.
//   - cache growth against the volume's size: the disk emptyDir's sizeLimit does not bound the Mountpoint Runner's cache (the kubelet
//     does not evict the system-node-critical Mountpoint Runner Pod), while tmpfs and ephemeral volumes stop at their size; and
//     --max-cache-size keeps each mount within its share.
//   - a Mountpoint Runner Pod crash with leftovers, to test the startup cleanup.
//   - a planted `uid-X` before a launch, to test the pre-launch removal.
