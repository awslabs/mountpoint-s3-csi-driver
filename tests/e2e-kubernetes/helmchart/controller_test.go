package helmchart

import (
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// The controller only cleans up after V2 Mountpoint Pods, so the chart deploys it only with supportLegacyPodMounts. V2's
// headroom gate is part of that, so the gate remover's cluster-wide pod patch needs both supportLegacyPodMounts and
// experimental.reserveHeadroomForMountpointPods.
func TestControllerFollowsLegacyAndHeadroomValues(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		values                   string
		wantController           bool
		wantClusterWidePodsPatch bool
		wantRemoveGateEnv        bool
	}{
		{name: "defaults: V2 cleanup",
			values: ``, wantController: true},
		{name: "V2 support off: no controller",
			values: `supportLegacyPodMounts: false`},
		{name: "V2 support off, headroom on: still no controller",
			values: "supportLegacyPodMounts: false\nexperimental: {reserveHeadroomForMountpointPods: true}"},
		{name: "headroom on: V2 cleanup and gate removal",
			values: "experimental: {reserveHeadroomForMountpointPods: true}", wantController: true, wantClusterWidePodsPatch: true, wantRemoveGateEnv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifests, err := renderChart(t, tc.values)
			assert.NoError(t, err)

			deployment, hasDeployment := renderedObject(t, manifests, "Deployment", "s3-csi-controller")
			assert.Equals(t, tc.wantController, hasDeployment)
			assert.Equals(t, tc.wantRemoveGateEnv, strings.Contains(deployment, "REMOVE_HEADROOM_SCHEDULING_GATE"))
			for _, obj := range [][2]string{
				{"ServiceAccount", "s3-csi-driver-controller-sa"},
				{"Role", "s3-csi-driver-controller-role"},
				{"Role", "s3-csi-driver-controller-leader-election-role"},
			} {
				_, has := renderedObject(t, manifests, obj[0], obj[1])
				assert.Equals(t, tc.wantController, has)
			}

			doc, hasClusterRole := renderedObject(t, manifests, "ClusterRole", "s3-csi-driver-controller-cluster-role")
			assert.Equals(t, tc.wantController, hasClusterRole)
			if !hasClusterRole {
				return
			}
			var role rbacv1.ClusterRole
			assert.NoError(t, yaml.Unmarshal([]byte(doc), &role))
			assert.Equals(t, true, grants(role, "mountpoints3podattachments", "list"))
			assert.Equals(t, true, grants(role, "pods", "watch"))
			assert.Equals(t, tc.wantClusterWidePodsPatch, grants(role, "pods", "patch"))
		})
	}
}

// renderedObject returns the rendered document of the object with the given kind and name, if the chart rendered one.
func renderedObject(t *testing.T, manifests map[string]string, kind, name string) (string, bool) {
	t.Helper()
	for path, manifest := range manifests {
		if !strings.HasSuffix(path, ".yaml") {
			continue
		}
		for _, doc := range strings.Split(manifest, "\n---") {
			var meta struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			assert.NoError(t, yaml.Unmarshal([]byte(doc), &meta))
			if meta.Kind == kind && meta.Metadata.Name == name {
				return doc, true
			}
		}
	}
	return "", false
}

// grants reports whether role allows verb on resource.
func grants(role rbacv1.ClusterRole, resource, verb string) bool {
	return slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
		return slices.Contains(rule.Resources, resource) && slices.Contains(rule.Verbs, verb)
	})
}
