package helmchart

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

func TestMountpointRunnerDaemonSetRejectsInvalidMemory(t *testing.T) {
	for _, testCase := range []struct {
		name                string
		mountpointRunner    string
		expectedErrContains string
	}{
		{
			name:                "memoryLimitStrategy unknown",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: halves}`,
			expectedErrContains: "memoryLimitStrategy must be one of",
		},
		{
			name:                "equalSplit, no memory request",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: equalSplit, resources: null}`,
			expectedErrContains: "resources.requests.memory is required when memoryLimitStrategy=equalSplit",
		},
		{
			name:                "equalSplit + maxVolumesPerNode 0",
			mountpointRunner:    `{maxVolumesPerNode: 0, memoryLimitStrategy: equalSplit, resources: {requests: {memory: 4Gi}}}`,
			expectedErrContains: "maxVolumesPerNode is required and must be greater than 0 when memoryLimitStrategy=equalSplit",
		},
		{
			name:                "memory request at the 64 MiB reserve",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: equalSplit, resources: {requests: {memory: 64Mi}}}`,
			expectedErrContains: "is at or below the 64 MiB the Mountpoint Runner reserves for its own process",
		},
		{
			name:                "memory share under 512 MiB",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: equalSplit, resources: {requests: {memory: 1Gi}}}`,
			expectedErrContains: "gives 240 MiB per Mountpoint process, below Mountpoint's minimum --memory-target of 512 MiB",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := renderMountpointRunnerDaemonSet(t, "mountpointRunner: "+testCase.mountpointRunner)
			if err == nil {
				t.Fatal("expected the chart to fail to render")
			}
			assert.Contains(t, err.Error(), testCase.expectedErrContains)
		})
	}
}

func TestMountpointRunnerDaemonSetRejectsInvalidCache(t *testing.T) {
	// Helm merges each row over the default mountpointRunner values.
	for _, testCase := range []struct {
		name                string
		mountpointRunner    string
		expectedErrContains string
	}{
		// Cache volume
		{
			name:                "cache, no emptyDir nor ephemeral",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {limitStrategy: none}}`,
			expectedErrContains: "cache must set exactly one of emptyDir or ephemeral",
		},
		{
			name:                "cache + emptyDir + ephemeral",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {emptyDir: {sizeLimit: 2Gi}, ephemeral: {storageClassName: gp3, resourceRequests: 10Gi}, limitStrategy: none}}`,
			expectedErrContains: "cache must set exactly one of emptyDir or ephemeral",
		},
		{
			name:                "emptyDir, unknown medium",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {emptyDir: {medium: HugePages-2Mi}, limitStrategy: none}}`,
			expectedErrContains: `cache.emptyDir.medium must be "" (node disk) or "Memory" (tmpfs), got "HugePages-2Mi"`,
		},
		{
			name:                "equalSplit + emptyDir, no sizeLimit",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {emptyDir: {}, limitStrategy: equalSplit}}`,
			expectedErrContains: `cache.emptyDir.sizeLimit is required when cache.limitStrategy is "equalSplit"`,
		},
		{
			name:                "equalSplit + emptyDir, empty sizeLimit",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {emptyDir: {sizeLimit: ""}, limitStrategy: equalSplit}}`,
			expectedErrContains: `cache.emptyDir.sizeLimit is required when cache.limitStrategy is "equalSplit"`,
		},
		{
			name:                "ephemeral, no storageClassName",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {ephemeral: {resourceRequests: 10Gi}, limitStrategy: none}}`,
			expectedErrContains: "cache.ephemeral.storageClassName is required",
		},
		{
			name:                "ephemeral, no resourceRequests",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {ephemeral: {storageClassName: gp3}, limitStrategy: none}}`,
			expectedErrContains: "cache.ephemeral.resourceRequests is required",
		},
		// Cache limit
		{
			name:                "cache, no limitStrategy",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {emptyDir: {sizeLimit: 2Gi}}}`,
			expectedErrContains: `cache.limitStrategy must be one of [equalSplit none], got ""`,
		},
		{
			name:                "equalSplit + maxVolumesPerNode 0",
			mountpointRunner:    `{maxVolumesPerNode: 0, memoryLimitStrategy: none, cache: {emptyDir: {sizeLimit: 2Gi}, limitStrategy: equalSplit}}`,
			expectedErrContains: "maxVolumesPerNode is required and must be greater than 0 when cache.limitStrategy=equalSplit",
		},
		{
			// 95% of 3Mi split 4 ways is 0.71 MiB.
			name:                "equalSplit, cache share under 1 MiB",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {emptyDir: {sizeLimit: 3Mi}, limitStrategy: equalSplit}}`,
			expectedErrContains: "no whole MiB of --max-cache-size. Raise cache.emptyDir.sizeLimit",
		},
		// Memory target Integration for tmpfs
		{
			// (2112Mi - 64Mi) / 4 is exactly 512 MiB, so only counting the 1Gi tmpfs against the memory request rejects this.
			name:                "tmpfs, memory share under 512 MiB",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: equalSplit, resources: {requests: {memory: 2112Mi}}, cache: {emptyDir: {sizeLimit: 1Gi, medium: Memory}, limitStrategy: equalSplit}}`,
			expectedErrContains: "the 1024 MiB tmpfs cache volume, which split across maxVolumesPerNode=4 gives 256 MiB per Mountpoint process, below Mountpoint's minimum --memory-target of 512 MiB. Raise resources.requests.memory or lower maxVolumesPerNode, or lower cache.emptyDir.sizeLimit.",
		},
		{
			// A YAML number reaches the chart as a float, which renders in exponent form.
			name:                "tmpfs given in bytes, memory share under 512 MiB",
			mountpointRunner:    `{maxVolumesPerNode: 4, memoryLimitStrategy: equalSplit, resources: {requests: {memory: 2112Mi}}, cache: {emptyDir: {sizeLimit: 1073741824, medium: Memory}, limitStrategy: equalSplit}}`,
			expectedErrContains: "the 1024 MiB tmpfs cache volume, which split across maxVolumesPerNode=4 gives 256 MiB per Mountpoint process",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := renderMountpointRunnerDaemonSet(t, "mountpointRunner: "+testCase.mountpointRunner)
			if err == nil {
				t.Fatal("expected the chart to fail to render")
			}
			assert.Contains(t, err.Error(), testCase.expectedErrContains)
		})
	}
}

func TestMountpointRunnerDaemonSetGrantsCacheCapabilitiesOnlyWithACache(t *testing.T) {
	t.Run("grants CHOWN, DAC_OVERRIDE and FOWNER with a cache", func(t *testing.T) {
		manifest, err := renderMountpointRunnerDaemonSet(t, `mountpointRunner: {maxVolumesPerNode: 4, memoryLimitStrategy: none, cache: {emptyDir: {sizeLimit: 2Gi}, limitStrategy: equalSplit}}`)
		assert.NoError(t, err)
		assert.Contains(t, manifest, "- CHOWN")
		assert.Contains(t, manifest, "- DAC_OVERRIDE")
		assert.Contains(t, manifest, "- FOWNER")
	})

	t.Run("grants none of CHOWN, DAC_OVERRIDE and FOWNER without a cache", func(t *testing.T) {
		manifest, err := renderMountpointRunnerDaemonSet(t, `mountpointRunner: {maxVolumesPerNode: 4, memoryLimitStrategy: none}`)
		assert.NoError(t, err)
		assert.Equals(t, false, strings.Contains(manifest, "- CHOWN"))
		assert.Equals(t, false, strings.Contains(manifest, "- DAC_OVERRIDE"))
		assert.Equals(t, false, strings.Contains(manifest, "- FOWNER"))
	})
}

// renderMountpointRunnerDaemonSet renders the chart with values, a values file's YAML, and returns the Mountpoint Runner DaemonSet's manifest.
func renderMountpointRunnerDaemonSet(t *testing.T, values string) (string, error) {
	t.Helper()
	manifests, err := renderChart(t, values)
	return manifests[templatePath("mountpoint-runner-daemonset.yaml")], err
}

// The capabilities the Mountpoint Runner adds back are checked by TestMountpointRunnerDaemonSetGrantsCacheCapabilitiesOnlyWithACache.
func TestMountpointRunnerIsUnprivilegedAndCannotEscalate(t *testing.T) {
	for name, values := range cacheValues {
		t.Run(name, func(t *testing.T) {
			mountpointRunner := findWorkload(t, renderWorkloads(t, values), "DaemonSet", mountpointRunnerDaemonSet)

			// Pod: no node network (IMDS unreachable at hop limit 1), no host PID namespace, no Kubernetes API token.
			assert.Equals(t, false, mountpointRunner.pod.HostNetwork)
			assert.Equals(t, false, mountpointRunner.pod.HostPID)
			assert.Equals(t, false, mountpointRunner.pod.HostIPC)
			if mountpointRunner.pod.AutomountServiceAccountToken == nil || *mountpointRunner.pod.AutomountServiceAccountToken {
				t.Error("the Mountpoint Runner Pod must set automountServiceAccountToken: false")
			}

			containers := allContainers(mountpointRunner.pod)
			assert.Equals(t, 1, len(containers))
			sc := containers[0].SecurityContext
			if sc == nil {
				t.Fatal("the mountpoint-runner container has no securityContext")
			}
			if sc.Privileged != nil && *sc.Privileged {
				t.Error("the mountpoint-runner container must not be privileged")
			}
			if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
				t.Error("the mountpoint-runner container must set allowPrivilegeEscalation: false")
			}
			if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
				t.Error("the mountpoint-runner container must set readOnlyRootFilesystem: true")
			}
			if sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Error("the mountpoint-runner container must use the RuntimeDefault seccomp profile")
			}
			if sc.Capabilities == nil {
				t.Fatal("the mountpoint-runner container sets no capabilities")
			}
			assert.Equals(t, []corev1.Capability{"ALL"}, sc.Capabilities.Drop)
		})
	}
}

// The comm volume holds every mount's credentials, which must never be written to the node's disk.
func TestMountpointRunnerCommVolumeIsAMemoryBackedTmpfs(t *testing.T) {
	daemonSets, err := renderDaemonSets(t, narrowDefault+`additionalDaemonSets:
  big: {node: {nodeSelector: {pool: big}}, mountpointRunner: {maxVolumesPerNode: 32, memoryLimitStrategy: none}}`)
	assert.NoError(t, err)
	mountpointRunners := 0
	for name, ds := range daemonSets {
		if !strings.HasPrefix(name, mountpointRunnerDaemonSet) {
			continue
		}
		mountpointRunners++
		var comm *corev1.Volume
		for i, v := range ds.Spec.Template.Spec.Volumes {
			if v.Name == "comm" {
				comm = &ds.Spec.Template.Spec.Volumes[i]
			}
		}
		if comm == nil || comm.EmptyDir == nil {
			t.Fatalf("%s: no comm emptyDir volume", name)
		}
		assert.Equals(t, corev1.StorageMediumMemory, comm.EmptyDir.Medium)
		if comm.EmptyDir.SizeLimit == nil || comm.EmptyDir.SizeLimit.String() != "10Mi" {
			t.Errorf("%s: comm sizeLimit is %v, want 10Mi", name, comm.EmptyDir.SizeLimit)
		}
	}
	assert.Equals(t, 2, mountpointRunners)
}
