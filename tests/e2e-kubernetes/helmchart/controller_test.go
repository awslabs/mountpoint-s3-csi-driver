package helmchart

import (
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// The controller only cleans up after V2 Mountpoint Pods (supportLegacyPodMounts) and removes V2's headroom
// scheduling gate (experimental.reserveHeadroomForMountpointPods), so the chart deploys it, and grants each of those
// jobs its permissions, only when the matching value asks for it.
func TestControllerFollowsLegacyAndHeadroomValues(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		values                   string
		wantController           bool
		wantMountpointNsRole     bool
		wantS3PAAccess           bool
		wantClusterWidePodsPatch bool
	}{
		{name: "defaults: V2 cleanup only",
			values: ``, wantController: true, wantMountpointNsRole: true, wantS3PAAccess: true},
		{name: "neither value: no controller",
			values: `supportLegacyPodMounts: false`},
		{name: "headroom only: gate removal, no V2 cleanup",
			values: "supportLegacyPodMounts: false\nexperimental: {reserveHeadroomForMountpointPods: true}", wantController: true, wantClusterWidePodsPatch: true},
		{name: "both",
			values: "experimental: {reserveHeadroomForMountpointPods: true}", wantController: true, wantMountpointNsRole: true, wantS3PAAccess: true, wantClusterWidePodsPatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifests, err := renderChart(t, tc.values)
			assert.NoError(t, err)

			_, hasDeployment := renderedObject(t, manifests, "Deployment", "s3-csi-controller")
			assert.Equals(t, tc.wantController, hasDeployment)
			_, hasSA := renderedObject(t, manifests, "ServiceAccount", "s3-csi-driver-controller-sa")
			assert.Equals(t, tc.wantController, hasSA)
			_, hasNsRole := renderedObject(t, manifests, "Role", "s3-csi-driver-controller-role")
			assert.Equals(t, tc.wantMountpointNsRole, hasNsRole)

			doc, hasClusterRole := renderedObject(t, manifests, "ClusterRole", "s3-csi-driver-controller-cluster-role")
			assert.Equals(t, tc.wantController, hasClusterRole)
			if !hasClusterRole {
				return
			}
			var role rbacv1.ClusterRole
			assert.NoError(t, yaml.Unmarshal([]byte(doc), &role))
			assert.Equals(t, tc.wantS3PAAccess, grants(role, "mountpoints3podattachments", "list"))
			assert.Equals(t, tc.wantClusterWidePodsPatch, grants(role, "pods", "patch"))
			assert.Equals(t, true, grants(role, "pods", "watch"))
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
