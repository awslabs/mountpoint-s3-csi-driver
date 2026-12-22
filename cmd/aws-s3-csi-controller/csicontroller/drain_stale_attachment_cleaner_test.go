package csicontroller_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/awslabs/mountpoint-s3-csi-driver/cmd/aws-s3-csi-controller/csicontroller"
	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

const (
	mountpointNamespace = "mount-s3"

	testNode = "test-node"
)

// newDrainCleaner builds a DrainStaleAttachmentCleaner backed by a fake client seeded with objs.
func newDrainCleaner(t *testing.T, objs ...client.Object) (client.Client, *csicontroller.DrainStaleAttachmentCleaner) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objs...).Build()
	return c, csicontroller.NewDrainStaleAttachmentCleaner(c, mountpointNamespace)
}

// newMountpointPod returns a Mountpoint Pod (in the Mountpoint namespace, not a Headroom Pod) with
// the given phase, created just now.
func newMountpointPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         mountpointNamespace,
			UID:               types.UID(uuid.New().String()),
			CreationTimestamp: metav1.Now(),
			// V2 sets this label on every Mountpoint Pod it creates.
			Labels: map[string]string{mppod.LabelCSIDriverVersion: "v2.9.2"},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// s3paWith builds an S3PA whose single Mountpoint Pod holds the given workload UIDs, each attached
// `age` ago.
func s3paWith(name, mpPodName string, age time.Duration, workloadUIDs ...string) *crdv2.MountpointS3PodAttachment {
	attachTime := metav1.NewTime(time.Now().UTC().Add(-age))
	var atts []crdv2.WorkloadAttachment
	for _, uid := range workloadUIDs {
		atts = append(atts, crdv2.WorkloadAttachment{WorkloadPodUID: uid, AttachmentTime: attachTime})
	}
	return &crdv2.MountpointS3PodAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: crdv2.MountpointS3PodAttachmentSpec{
			NodeName:                   testNode,
			PersistentVolumeName:       "test-pv",
			VolumeID:                   "test-vol-id",
			MountpointS3PodAttachments: map[string][]crdv2.WorkloadAttachment{mpPodName: atts},
		},
	}
}

func TestDrainStaleAttachmentCleaner(t *testing.T) {
	ctx := context.Background()

	t.Run("Stale workload cleanup", func(t *testing.T) {
		t.Run("removes stale workload, annotates emptied Mountpoint Pod, deletes emptied S3PA", func(t *testing.T) {
			staleUID := uuid.New().String()
			mpPod := newMountpointPod("mp-1", corev1.PodRunning)
			// Attachment is old and its workload pod does NOT exist -> stale.
			s3pa := s3paWith("s3pa-1", mpPod.Name, 5*time.Minute, staleUID)

			c, cleaner := newDrainCleaner(t, mpPod, s3pa)
			assert.NoError(t, cleaner.RunCleanup(ctx))

			// Mountpoint Pod annotated needs-unmount.
			got := &corev1.Pod{}
			assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: mpPod.Name}, got))
			if got.Annotations[mppod.AnnotationNeedsUnmount] != "true" {
				t.Fatalf("expected needs-unmount annotation, got %v", got.Annotations)
			}

			// S3PA deleted (no Mountpoint Pods left).
			err := c.Get(ctx, client.ObjectKey{Name: s3pa.Name}, &crdv2.MountpointS3PodAttachment{})
			if !apierrors.IsNotFound(err) {
				t.Fatalf("expected S3PA to be deleted, get err=%v", err)
			}
		})

		for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
			t.Run("removes attachment whose workload pod has "+string(phase), func(t *testing.T) {
				workload := newWorkloadPod()
				workload.Status.Phase = phase
				mpPod := newMountpointPod("mp-1", corev1.PodRunning)
				s3pa := s3paWith("s3pa-1", mpPod.Name, 5*time.Minute, string(workload.UID))

				c, cleaner := newDrainCleaner(t, workload, mpPod, s3pa)
				assert.NoError(t, cleaner.RunCleanup(ctx))

				got := &corev1.Pod{}
				assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: mpPod.Name}, got))
				assert.Equals(t, "true", got.Annotations[mppod.AnnotationNeedsUnmount])
				assertS3PADeleted(t, c, s3pa.Name)
			})
		}

		for _, testCase := range []struct {
			name        string
			phase       corev1.PodPhase
			terminating bool
		}{
			{name: "keeps attachment whose workload pod is Pending", phase: corev1.PodPending},
			{name: "keeps attachment whose workload pod is Running", phase: corev1.PodRunning},
			// A terminating Pod still uses its volume until its containers exit.
			{name: "keeps attachment whose workload pod is Running and terminating", phase: corev1.PodRunning, terminating: true},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				workload := newWorkloadPod()
				workload.Status.Phase = testCase.phase
				if testCase.terminating {
					workload.DeletionTimestamp = new(metav1.Now())
					workload.Finalizers = []string{"dummy-finalizer"}
				}
				mpPod := newMountpointPod("mp-1", corev1.PodRunning)
				s3pa := s3paWith("s3pa-1", mpPod.Name, 5*time.Minute, string(workload.UID))

				c, cleaner := newDrainCleaner(t, workload, mpPod, s3pa)
				assert.NoError(t, cleaner.RunCleanup(ctx))

				got := &crdv2.MountpointS3PodAttachment{}
				assert.NoError(t, c.Get(ctx, client.ObjectKey{Name: s3pa.Name}, got))
				assert.Equals(t, 1, len(got.Spec.MountpointS3PodAttachments[mpPod.Name]))
			})
		}

		t.Run("keeps a shared Mountpoint Pod while another of its workloads runs", func(t *testing.T) {
			finished := newWorkloadPod()
			finished.Status.Phase = corev1.PodSucceeded
			running := newWorkloadPod()
			running.Status.Phase = corev1.PodRunning
			mpPod := newMountpointPod("mp-1", corev1.PodRunning)
			s3pa := s3paWith("s3pa-1", mpPod.Name, 5*time.Minute, string(finished.UID), string(running.UID))

			c, cleaner := newDrainCleaner(t, finished, running, mpPod, s3pa)
			assert.NoError(t, cleaner.RunCleanup(ctx))

			gotPod := &corev1.Pod{}
			assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: mpPod.Name}, gotPod))
			assert.Equals(t, "", gotPod.Annotations[mppod.AnnotationNeedsUnmount])
			got := &crdv2.MountpointS3PodAttachment{}
			assert.NoError(t, c.Get(ctx, client.ObjectKey{Name: s3pa.Name}, got))
			var uids []string
			for _, attachment := range got.Spec.MountpointS3PodAttachments[mpPod.Name] {
				uids = append(uids, attachment.WorkloadPodUID)
			}
			assert.Equals(t, []string{string(running.UID)}, uids)
		})

		t.Run("keeps attachment that is too new even if workload pod is missing", func(t *testing.T) {
			staleUID := uuid.New().String()
			mpPod := newMountpointPod("mp-1", corev1.PodRunning)
			// Missing workload, but attachment is younger than the staleness threshold.
			s3pa := s3paWith("s3pa-1", mpPod.Name, 30*time.Second, staleUID)

			c, cleaner := newDrainCleaner(t, mpPod, s3pa)
			assert.NoError(t, cleaner.RunCleanup(ctx))

			got := &crdv2.MountpointS3PodAttachment{}
			assert.NoError(t, c.Get(ctx, client.ObjectKey{Name: s3pa.Name}, got))
			if len(got.Spec.MountpointS3PodAttachments[mpPod.Name]) != 1 {
				t.Fatalf("expected new attachment to be kept, got %v", got.Spec.MountpointS3PodAttachments)
			}
		})

		t.Run("keeps attachment that is too new even if workload pod has Succeeded", func(t *testing.T) {
			workload := newWorkloadPod()
			workload.Status.Phase = corev1.PodSucceeded
			mpPod := newMountpointPod("mp-1", corev1.PodRunning)
			s3pa := s3paWith("s3pa-1", mpPod.Name, 30*time.Second, string(workload.UID))

			c, cleaner := newDrainCleaner(t, workload, mpPod, s3pa)
			assert.NoError(t, cleaner.RunCleanup(ctx))

			got := &crdv2.MountpointS3PodAttachment{}
			assert.NoError(t, c.Get(ctx, client.ObjectKey{Name: s3pa.Name}, got))
			assert.Equals(t, 1, len(got.Spec.MountpointS3PodAttachments[mpPod.Name]))
		})
	})

	t.Run("Succeeded Mountpoint Pod cleanup", func(t *testing.T) {
		t.Run("deletes Succeeded Mountpoint Pod", func(t *testing.T) {
			mpPod := newMountpointPod("mp-done", corev1.PodSucceeded)
			c, cleaner := newDrainCleaner(t, mpPod)
			assert.NoError(t, cleaner.RunCleanup(ctx))

			err := c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: mpPod.Name}, &corev1.Pod{})
			if !apierrors.IsNotFound(err) {
				t.Fatalf("expected succeeded Mountpoint Pod to be deleted, get err=%v", err)
			}
		})

		// Only Succeeded Mountpoint Pods are deleted here. Running pods are still doing work, Failed pods
		// are kept so their state is preserved for debugging rather than silently reaped, and a Pending
		// pod is deleted only once no S3PA references it and it's older than the threshold (below).
		for _, tc := range []struct {
			name  string
			phase corev1.PodPhase
		}{
			{"does not delete Running Mountpoint Pod", corev1.PodRunning},
			{"does not delete Pending Mountpoint Pod", corev1.PodPending},
			{"does not delete Failed Mountpoint Pod", corev1.PodFailed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mpPod := newMountpointPod("mp-"+string(tc.phase), tc.phase)
				c, cleaner := newDrainCleaner(t, mpPod)
				assert.NoError(t, cleaner.RunCleanup(ctx))

				assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: mpPod.Name}, &corev1.Pod{}))
			})
		}
	})

	t.Run("Unreferenced Pending Mountpoint Pod cleanup", func(t *testing.T) {
		createdAgo := func(pod *corev1.Pod, age time.Duration) *corev1.Pod {
			pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
			return pod
		}
		mpPodExists := func(t *testing.T, c client.Client, name string) bool {
			err := c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: name}, &corev1.Pod{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("unexpected error getting Mountpoint Pod %q: %v", name, err)
			}
			return err == nil
		}

		t.Run("deletes a Pending Mountpoint Pod that no S3PA references", func(t *testing.T) {
			mpPod := createdAgo(newMountpointPod("mp-pending", corev1.PodPending), 5*time.Minute)
			c, cleaner := newDrainCleaner(t, mpPod)
			assert.NoError(t, cleaner.RunCleanup(ctx))
			assert.Equals(t, false, mpPodExists(t, c, mpPod.Name))
		})

		t.Run("deletes it on the next sweep once its last workload is gone", func(t *testing.T) {
			mpPod := createdAgo(newMountpointPod("mp-pending", corev1.PodPending), 5*time.Minute)
			s3pa := s3paWith("s3pa-1", mpPod.Name, 5*time.Minute, uuid.New().String())
			c, cleaner := newDrainCleaner(t, mpPod, s3pa)
			assert.NoError(t, cleaner.RunCleanup(ctx)) // drops it from the S3PA
			assert.Equals(t, true, mpPodExists(t, c, mpPod.Name))
			assert.NoError(t, cleaner.RunCleanup(ctx))
			assert.Equals(t, false, mpPodExists(t, c, mpPod.Name))
		})

		for _, tc := range []struct {
			name  string
			phase corev1.PodPhase
			age   time.Duration
			inUse bool
		}{
			{name: "keeps a Pending Mountpoint Pod an S3PA references", phase: corev1.PodPending, age: 5 * time.Minute, inUse: true},
			{name: "keeps a Pending Mountpoint Pod younger than the threshold", phase: corev1.PodPending, age: 30 * time.Second},
			{name: "keeps an unreferenced Running Mountpoint Pod", phase: corev1.PodRunning, age: 5 * time.Minute},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mpPod := createdAgo(newMountpointPod("mp-1", tc.phase), tc.age)
				objs := []client.Object{mpPod}
				if tc.inUse {
					workload := newWorkloadPod()
					objs = append(objs, workload, s3paWith("s3pa-1", mpPod.Name, 5*time.Minute, string(workload.UID)))
				}
				c, cleaner := newDrainCleaner(t, objs...)
				assert.NoError(t, cleaner.RunCleanup(ctx))
				assert.Equals(t, true, mpPodExists(t, c, mpPod.Name))
			})
		}

		t.Run("keeps a Pending Pod in the Mountpoint namespace that isn't a Mountpoint Pod", func(t *testing.T) {
			other := createdAgo(newMountpointPod("not-a-mountpoint-pod", corev1.PodPending), 5*time.Minute)
			other.Labels = nil
			c, cleaner := newDrainCleaner(t, other)
			assert.NoError(t, cleaner.RunCleanup(ctx))
			assert.Equals(t, true, mpPodExists(t, c, other.Name))
		})
	})

	t.Run("Headroom Pod cleanup", func(t *testing.T) {
		t.Run("deletes leftover Headroom Pod when workload is gone", func(t *testing.T) {
			hrPod := newHeadroomPod(uuid.New().String())
			c, cleaner := newDrainCleaner(t, hrPod)
			assert.NoError(t, cleaner.RunCleanup(ctx))

			err := c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: hrPod.Name}, &corev1.Pod{})
			if !apierrors.IsNotFound(err) {
				t.Fatalf("expected leftover Headroom Pod to be deleted, get err=%v", err)
			}
		})

		t.Run("keeps Headroom Pod when workload exists and is unscheduled", func(t *testing.T) {
			workload := newWorkloadPod()
			hrPod := newHeadroomPod(string(workload.UID))
			c, cleaner := newDrainCleaner(t, workload, hrPod)
			assert.NoError(t, cleaner.RunCleanup(ctx))

			assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: mountpointNamespace, Name: hrPod.Name}, &corev1.Pod{}))
		})

		for _, testCase := range []struct {
			name  string
			setup func() ([]client.Object, []client.Object)
		}{
			{
				name: "should not delete Headroom Pod when Workload Pod is scheduled but pending",
				setup: func() ([]client.Object, []client.Object) {
					workloadPod := newWorkloadPod()
					workloadPod.Spec.NodeName = testNode
					workloadPod.Status.Phase = corev1.PodPending
					hrPod := newHeadroomPod(string(workloadPod.GetUID()))
					return []client.Object{workloadPod, hrPod}, []client.Object{}
				},
			},
			{
				name: "should delete Headroom Pod when Workload Pod is scheduled and running",
				setup: func() ([]client.Object, []client.Object) {
					workloadPod := newWorkloadPod()
					workloadPod.Spec.NodeName = testNode
					workloadPod.Status.Phase = corev1.PodRunning
					hrPod := newHeadroomPod(string(workloadPod.GetUID()))
					return []client.Object{workloadPod, hrPod}, []client.Object{hrPod}
				},
			},
			{
				name: "should delete Headroom Pod when Workload Pod is scheduled and succeeded",
				setup: func() ([]client.Object, []client.Object) {
					workloadPod := newWorkloadPod()
					workloadPod.Spec.NodeName = testNode
					workloadPod.Status.Phase = corev1.PodSucceeded
					hrPod := newHeadroomPod(string(workloadPod.GetUID()))
					return []client.Object{workloadPod, hrPod}, []client.Object{hrPod}
				},
			},
			{
				name: "should delete Headroom Pod when Workload Pod is scheduled and failed",
				setup: func() ([]client.Object, []client.Object) {
					workloadPod := newWorkloadPod()
					workloadPod.Spec.NodeName = testNode
					workloadPod.Status.Phase = corev1.PodFailed
					hrPod := newHeadroomPod(string(workloadPod.GetUID()))
					return []client.Object{workloadPod, hrPod}, []client.Object{hrPod}
				},
			},
			{
				name: "should delete Headroom Pod when Workload Pod is terminating",
				setup: func() ([]client.Object, []client.Object) {
					workloadPod := newWorkloadPod()
					workloadPod.DeletionTimestamp = new(metav1.Now())
					workloadPod.Finalizers = []string{"dummy-finalizer"}
					hrPod := newHeadroomPod(string(workloadPod.GetUID()))
					return []client.Object{workloadPod, hrPod}, []client.Object{hrPod}
				},
			},
			{
				name: "should handle mixed scenarios correctly",
				setup: func() ([]client.Object, []client.Object) {
					// Active Workload Pod (unscheduled) - Headroom Pod should stay
					activeWorkload := newWorkloadPod()
					activeHrPod := newHeadroomPod(string(activeWorkload.GetUID()))

					// Running Workload Pod - Headroom Pod should be deleted
					runningWorkload := newWorkloadPod()
					runningWorkload.Spec.NodeName = testNode
					runningWorkload.Status.Phase = corev1.PodRunning
					runningHrPod := newHeadroomPod(string(runningWorkload.GetUID()))

					// Orphaned Headroom Pod - should be deleted
					orphanedHrPod := newHeadroomPod(uuid.New().String())

					return []client.Object{
						activeWorkload, activeHrPod,
						runningWorkload, runningHrPod,
						orphanedHrPod,
					}, []client.Object{runningHrPod, orphanedHrPod}
				},
			},
			{
				name: "should handle multiple Headroom Pods for the same Workload Pod",
				setup: func() ([]client.Object, []client.Object) {
					workloadPod := newWorkloadPod()
					workloadPod.Spec.NodeName = testNode
					workloadPod.Status.Phase = corev1.PodRunning

					hrPod1 := newHeadroomPod(string(workloadPod.GetUID()))
					hrPod2 := newHeadroomPod(string(workloadPod.GetUID()))

					return []client.Object{workloadPod, hrPod1, hrPod2}, []client.Object{hrPod1, hrPod2}
				},
			},
			{
				name: "should ignore Headroom-named Pods in different namespaces",
				setup: func() ([]client.Object, []client.Object) {
					orphanedUID := uuid.New().String()

					// Headroom Pod in correct namespace - should be deleted
					hrPodCorrectNs := newHeadroomPod(orphanedUID)

					// Headroom-named Pod in different namespace - should be ignored
					hrPodDiffNs := newHeadroomPod(orphanedUID)
					hrPodDiffNs.Namespace = "some-other-namespace"

					return []client.Object{hrPodCorrectNs, hrPodDiffNs}, []client.Object{hrPodCorrectNs}
				},
			},
			{
				name: "should handle empty cluster gracefully",
				setup: func() ([]client.Object, []client.Object) {
					return nil, nil
				},
			},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				allPods, shouldBeDeleted := testCase.setup()
				c, cleaner := newDrainCleaner(t, allPods...)
				assert.NoError(t, cleaner.RunCleanup(ctx))

				verifyHeadroomPodDeletions(t, c, shouldBeDeleted)
			})
		}
	})
}

func TestDrainStaleAttachmentCleanerDeletesEmptyS3PA(t *testing.T) {
	// Left behind when a reconciler teardown is interrupted after emptying the S3PA
	for name, attachments := range map[string]map[string][]crdv2.WorkloadAttachment{
		"no Mountpoint Pods":               {},
		"Mountpoint Pod with no workloads": {"mp-1": {}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s3pa := newS3PA("s3pa-empty", attachments)
			c, cleaner := newDrainCleaner(t, s3pa)

			assert.NoError(t, cleaner.RunCleanup(ctx))
			assertS3PADeleted(t, c, s3pa.Name)
		})
	}
}

func newS3PA(name string, attachments map[string][]crdv2.WorkloadAttachment) *crdv2.MountpointS3PodAttachment {
	return &crdv2.MountpointS3PodAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: crdv2.MountpointS3PodAttachmentSpec{
			NodeName:                   testNode,
			PersistentVolumeName:       "test-pv",
			VolumeID:                   "test-vol-id",
			MountpointS3PodAttachments: attachments,
		},
	}
}

func assertS3PADeleted(t *testing.T, c client.Client, name string) {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Name: name}, &crdv2.MountpointS3PodAttachment{})
	if err == nil {
		t.Errorf("expected S3PodAttachment %q to be deleted, but it still exists", name)
	} else if !apierrors.IsNotFound(err) {
		t.Errorf("unexpected error checking S3PodAttachment %q: %v", name, err)
	}
}

func verifyHeadroomPodDeletions(t *testing.T, c client.Client, expectedDeleted []client.Object) {
	for _, obj := range expectedDeleted {
		err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), &corev1.Pod{})
		if err == nil {
			t.Errorf("Expected Headroom Pod %q to be deleted, but it still exists", obj.GetName())
		} else if !apierrors.IsNotFound(err) {
			t.Errorf("Unexpected error checking Headroom Pod %q: %v", obj.GetName(), err)
		}
	}
}

func newWorkloadPod() *corev1.Pod {
	uid := uuid.New().String()
	return &corev1.Pod{
		Name:      "workload-" + uid[:8],
		Namespace: "default",
		UID:       types.UID(uid),
	}
}

func newHeadroomPod(workloadPodUID string) *corev1.Pod {
	uid := uuid.New().String()
	return &corev1.Pod{
		Name:      "hr-pod-" + uid[:8],
		Namespace: mountpointNamespace,
		Labels: map[string]string{
			mppod.LabelHeadroomForPod: workloadPodUID,
		},
		UID: types.UID(uid),
	}
}

func testScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(crdv2.AddToScheme(scheme))
	return scheme
}
