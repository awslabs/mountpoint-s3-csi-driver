package csicontroller_test

import (
	"context"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/awslabs/mountpoint-s3-csi-driver/cmd/aws-s3-csi-controller/csicontroller"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// StaleAttachmentCleaner must be classified as a leader-election runnable so it only
// runs on the leader. This compile-time assertion fails to build if the contract is dropped.
var _ manager.LeaderElectionRunnable = (*csicontroller.StaleAttachmentCleaner)(nil)

func TestStaleAttachmentCleanerNeedLeaderElection(t *testing.T) {
	cleaner := csicontroller.NewStaleAttachmentCleaner(nil)
	assert.Equals(t, true, cleaner.NeedLeaderElection())
}

func TestStaleAttachmentCleaner(t *testing.T) {
	t.Run("Headroom Pod Cleanup", func(t *testing.T) {
		testCases := []struct {
			name  string
			setup func() ([]client.Object, []client.Object)
		}{
			{
				name: "should delete orphaned Headroom Pod when Workload Pod doesn't exist",
				setup: func() ([]client.Object, []client.Object) {
					hrPod := newHeadroomPod(uuid.New().String())
					return []client.Object{hrPod}, []client.Object{hrPod}
				},
			},
			{
				name: "should not delete Headroom Pod when Workload Pod exists and is unscheduled",
				setup: func() ([]client.Object, []client.Object) {
					workloadPod := newWorkloadPod()
					hrPod := newHeadroomPod(string(workloadPod.GetUID()))
					return []client.Object{workloadPod, hrPod}, []client.Object{}
				},
			},
		}

		for _, testCase := range testCases {
			t.Run(testCase.name, func(t *testing.T) {
				allPods, shouldBeDeleted := testCase.setup()
				client, cleaner := createStaleAttachmentCleaner(t, allPods, true)

				err := cleaner.RunCleanup(context.Background())
				assert.NoError(t, err)

				verifyHeadroomPodDeletions(t, client, shouldBeDeleted)
			})
		}

		t.Run("should not delete any Headroom Pods if feature is disabled", func(t *testing.T) {
			// Active Workload Pod
			activeWorkload := newWorkloadPod()
			activeHrPod := newHeadroomPod(string(activeWorkload.GetUID()))

			// Running Workload Pod
			runningWorkload := newWorkloadPod()
			runningWorkload.Spec.NodeName = testNode
			runningWorkload.Status.Phase = corev1.PodRunning
			runningHrPod := newHeadroomPod(string(runningWorkload.GetUID()))

			// Orphaned Headroom Pod
			orphanedHrPod := newHeadroomPod(uuid.New().String())

			allPods := []client.Object{
				activeWorkload, activeHrPod,
				runningWorkload, runningHrPod,
				orphanedHrPod,
			}

			c, cleaner := createStaleAttachmentCleaner(t, allPods, false)

			err := cleaner.RunCleanup(context.Background())
			assert.NoError(t, err)

			for _, pod := range allPods {
				err := c.Get(t.Context(), client.ObjectKeyFromObject(pod), pod)
				// Pod's shouldn't be deleted and `Get` should work without any errors
				assert.NoError(t, err)
			}
		})
	})

}

func createStaleAttachmentCleaner(t *testing.T, existingPods []client.Object, headroomPodsEnabled bool) (client.Client, *csicontroller.StaleAttachmentCleaner) {
	client := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(existingPods...).
		Build()

	reconciler := csicontroller.NewReconciler(client, mppodConfig(headroomPodsEnabled), testr.New(t))
	cleaner := csicontroller.NewStaleAttachmentCleaner(reconciler)
	return client, cleaner
}

func mppodConfig(headroomPodsEnabled bool) mppod.Config {
	config := mppod.Config{
		Namespace:         mountpointNamespace,
		PodLabels:         map[string]string{},
		HeadroomPodLabels: map[string]string{},
	}

	if headroomPodsEnabled {
		config.HeadroomPriorityClassName = "headroom-priority"
		config.PreemptingPriorityClassName = "preempting-priority"
	}

	return config
}
