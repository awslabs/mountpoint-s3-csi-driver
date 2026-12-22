package csicontroller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

func TestCacheOptionsStripManagedFields(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:          "pod",
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
	}}

	out, err := CacheOptions().DefaultTransform(pod)
	assert.NoError(t, err)
	assert.Equals(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod"}}, out)
}
