package csicontroller_test

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/awslabs/mountpoint-s3-csi-driver/cmd/aws-s3-csi-controller/csicontroller"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

func gatedPod(gates ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default"}}
	for _, gate := range gates {
		pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: gate})
	}
	return pod
}

func gateNames(pod *corev1.Pod) []string {
	names := []string{}
	for _, gate := range pod.Spec.SchedulingGates {
		names = append(names, gate.Name)
	}
	return names
}

func TestHeadroomGateRemover(t *testing.T) {
	const otherGate = "example.com/other-gate"
	podKey := types.NamespacedName{Namespace: "default", Name: "workload"}

	for _, tc := range []struct {
		name      string
		gates     []string
		wantGates []string
	}{
		{name: "removes the headroom gate", gates: []string{mppod.SchedulingGateReserveHeadroomForMountpointPod}, wantGates: []string{}},
		{name: "keeps other gates", gates: []string{otherGate, mppod.SchedulingGateReserveHeadroomForMountpointPod}, wantGates: []string{otherGate}},
		{name: "leaves a Pod without the headroom gate alone", gates: []string{otherGate}, wantGates: []string{otherGate}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(gatedPod(tc.gates...)).Build()
			_, err := csicontroller.NewHeadroomGateRemover(c).Reconcile(context.Background(), reconcile.Request{NamespacedName: podKey})
			assert.NoError(t, err)

			got := &corev1.Pod{}
			assert.NoError(t, c.Get(context.Background(), podKey, got))
			assert.Equals(t, tc.wantGates, gateNames(got))
		})
	}

	t.Run("ignores a Pod that no longer exists", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(testScheme()).Build()
		_, err := csicontroller.NewHeadroomGateRemover(c).Reconcile(context.Background(), reconcile.Request{NamespacedName: podKey})
		assert.NoError(t, err)
	})
}
