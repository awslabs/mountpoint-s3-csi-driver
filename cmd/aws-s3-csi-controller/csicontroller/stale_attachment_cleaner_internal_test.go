package csicontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/volumecontext"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

func TestStaleAttachmentCleanerClearsCreationExpectationWhenAttachmentIsObserved(t *testing.T) {
	testCases := []struct {
		name           string
		authSource     string
		workloadRole   string
		workloadSA     string
		workloadNS     string
		volumeAttrs    map[string]string
		workloadExists bool
	}{
		{
			name:       "driver authentication",
			authSource: credentialprovider.AuthenticationSourceDriver,
			workloadNS: "default",
		},
		{
			name:         "pod authentication",
			authSource:   credentialprovider.AuthenticationSourcePod,
			workloadRole: "arn:aws:iam::123456789012:role/workload",
			workloadSA:   "workload-sa",
			workloadNS:   "workload-namespace",
			volumeAttrs: map[string]string{
				volumecontext.AuthenticationSource: credentialprovider.AuthenticationSourcePod,
			},
		},
		{
			name:           "driver authentication with valid workload",
			authSource:     credentialprovider.AuthenticationSourceDriver,
			workloadNS:     "default",
			workloadExists: true,
		},
		{
			name:         "pod authentication with valid workload",
			authSource:   credentialprovider.AuthenticationSourcePod,
			workloadRole: "arn:aws:iam::123456789012:role/workload",
			workloadSA:   "workload-sa",
			workloadNS:   "workload-namespace",
			volumeAttrs: map[string]string{
				volumecontext.AuthenticationSource: credentialprovider.AuthenticationSourcePod,
			},
			workloadExists: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			const mountpointPodName = "mp-stale"
			fsGroup := int64(1000)

			pv := &corev1.PersistentVolume{
				Name: testPVName,
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: corev1.PersistentVolumeSource{
						CSI: &corev1.CSIPersistentVolumeSource{
							Driver:           mountpointCSIDriverName,
							VolumeHandle:     testVolumeID,
							VolumeAttributes: testCase.volumeAttrs,
						},
					},
					MountOptions: []string{"allow-delete", "region us-east-1"},
				},
			}
			workloadPod := &corev1.Pod{
				Name:      "workload",
				Namespace: testCase.workloadNS,
				UID:       "workload-uid",
				Spec: corev1.PodSpec{
					NodeName:           testNodeName,
					ServiceAccountName: testCase.workloadSA,
					SecurityContext:    &corev1.PodSecurityContext{FSGroup: &fsGroup},
				},
			}
			s3pa := newS3PA("s3pa-stale", map[string][]crdv2.WorkloadAttachment{
				mountpointPodName: {{
					WorkloadPodUID: string(workloadPod.UID),
					AttachmentTime: metav1.NewTime(time.Now().UTC().Add(-staleAttachmentThreshold - time.Second)),
				}},
			})
			s3pa.UID = "s3pa-uid"
			s3pa.Spec.MountOptions = strings.Join(pv.Spec.MountOptions, ",")
			s3pa.Spec.AuthenticationSource = testCase.authSource
			s3pa.Spec.WorkloadFSGroup = "1000"
			s3pa.Spec.WorkloadNamespace = testCase.workloadNS
			s3pa.Spec.WorkloadServiceAccountName = testCase.workloadSA
			s3pa.Spec.WorkloadServiceAccountIAMRoleARN = testCase.workloadRole
			mountpointPod := &corev1.Pod{
				Name:      mountpointPodName,
				Namespace: testPodConfig().Namespace,
			}

			objects := []client.Object{s3pa, mountpointPod}
			if testCase.workloadExists {
				objects = append(objects, workloadPod)
			}
			c, reconciler := newReconcilerWithObjects(t, objects...)
			fieldFilters := reconciler.buildFieldFilters(workloadPod, pv, testCase.workloadRole)
			reconciler.s3paExpectations.setPending(fieldFilters, s3pa.UID)

			cleaner := NewStaleAttachmentCleaner(reconciler)
			err := cleaner.RunCleanup(context.Background())
			assert.NoError(t, err)

			if testCase.workloadExists {
				current := &crdv2.MountpointS3PodAttachment{}
				err := c.Get(context.Background(), client.ObjectKeyFromObject(s3pa), current)
				assert.NoError(t, err)
				attachments := current.Spec.MountpointS3PodAttachments[mountpointPodName]
				if len(attachments) != 1 || attachments[0].WorkloadPodUID != string(workloadPod.UID) {
					t.Errorf("expected valid workload attachment to remain, got %v", attachments)
				}
			} else {
				assertS3PADeleted(t, c, s3pa.Name)
			}
			if reconciler.s3paExpectations.isPending(fieldFilters) {
				t.Error("expected creation expectation to be cleared after the stale cleaner observed the S3PA")
			}
		})
	}
}

func TestStaleAttachmentCleanerPreservesReplacementExpectation(t *testing.T) {
	for _, replacementName := range []string{"s3pa-replacement", "s3pa-stale"} {
		t.Run(replacementName, func(t *testing.T) {
			// The cleaner retains a snapshot of an attachment that reconciliation already replaced.
			stale := newS3PA("s3pa-stale", activeAttachments())
			stale.UID = "stale-uid"
			replacement := newS3PA(replacementName, activeAttachments())
			replacement.UID = "replacement-uid"
			_, reconciler := newReconcilerWithObjects(t, replacement)
			fieldFilters := fieldFiltersForS3PodAttachment(replacement)
			reconciler.s3paExpectations.setPending(fieldFilters, replacement.UID)

			cleaner := NewStaleAttachmentCleaner(reconciler)
			err := cleaner.cleanupStaleWorkloads(context.Background(), stale, nil)
			assert.NoError(t, err)
			if !reconciler.s3paExpectations.isPending(fieldFilters) {
				t.Fatal("the stale snapshot cleared the replacement's creation expectation")
			}

			err = cleaner.cleanupStaleWorkloads(context.Background(), replacement, nil)
			assert.NoError(t, err)
			if reconciler.s3paExpectations.isPending(fieldFilters) {
				t.Error("the replacement's creation expectation remains after observation")
			}
		})
	}
}

func TestStaleAttachmentCleanerDoesNotAllowCreationAfterEmptyCacheRead(t *testing.T) {
	workloadPod := &corev1.Pod{
		Name: "workload", Namespace: "default",
		Spec:   corev1.PodSpec{NodeName: testNodeName, SecurityContext: &corev1.PodSecurityContext{}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	pv := &corev1.PersistentVolume{
		Name: testPVName,
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: mountpointCSIDriverName, VolumeHandle: testVolumeID},
			},
		},
	}
	s3pa := newS3PA("s3pa-pending", activeAttachments())
	s3pa.UID = "pending-uid"
	s3pa.Spec.AuthenticationSource = credentialprovider.AuthenticationSourceDriver
	serviceAccount := &corev1.ServiceAccount{
		Name: defaultServiceAccount, Namespace: workloadPod.Namespace,
	}

	var reconciler *Reconciler
	createCalls := 0
	observed := false
	c := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(serviceAccount).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*crdv2.MountpointS3PodAttachmentList); ok {
					// The read returns empty, but the cleaner observes the attachment before List returns.
					observed = true
					return NewStaleAttachmentCleaner(reconciler).cleanupStaleWorkloads(ctx, s3pa, nil)
				}
				return c.List(ctx, list, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				createCalls++
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	reconciler = NewReconciler(c, testPodConfig(), logr.Discard())
	fieldFilters := reconciler.buildFieldFilters(workloadPod, pv, "")
	reconciler.s3paExpectations.setPending(fieldFilters, s3pa.UID)

	requeue, err := reconciler.spawnOrDeleteMountpointPodIfNeeded(
		context.Background(), workloadPod, &corev1.PersistentVolumeClaim{}, pv, mppod.DefaultPriorityClass)
	assert.NoError(t, err)
	assert.Equals(t, Requeue, requeue)
	assert.Equals(t, true, observed)
	assert.Equals(t, 0, createCalls)
	assert.Equals(t, false, reconciler.s3paExpectations.isPending(fieldFilters))
}

func TestStaleAttachmentCleanerDeletesEmptyS3PA(t *testing.T) {
	// Left behind when a reconciler teardown is interrupted after emptying the S3PA
	for name, attachments := range map[string]map[string][]crdv2.WorkloadAttachment{
		"no Mountpoint Pods":               {},
		"Mountpoint Pod with no workloads": {"mp-1": {}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s3pa := newS3PA("s3pa-empty", attachments)
			c, reconciler := newReconcilerWithObjects(t, s3pa)
			cleaner := NewStaleAttachmentCleaner(reconciler)

			// Kept on the first pass, and again if it changed since then
			assert.NoError(t, cleaner.RunCleanup(ctx))
			assertS3PAExists(t, c, s3pa.Name)
			assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(s3pa), s3pa))
			s3pa.Labels = map[string]string{"changed": "true"}
			assert.NoError(t, c.Update(ctx, s3pa))
			assert.NoError(t, cleaner.RunCleanup(ctx))
			assertS3PAExists(t, c, s3pa.Name)

			// Deleted once it is still unchanged on the next pass
			assert.NoError(t, cleaner.RunCleanup(ctx))
			assertS3PADeleted(t, c, s3pa.Name)
		})
	}
}

func TestStaleAttachmentCleanerRemovesMissingMountpointPods(t *testing.T) {
	ctx := context.Background()
	workloadPod := &corev1.Pod{Name: "workload-b", Namespace: "default", UID: "uid-b"}
	s3pa := newS3PA("s3pa-missing-mp", map[string][]crdv2.WorkloadAttachment{
		"mp-gone": {{WorkloadPodUID: "uid-b", AttachmentTime: metav1.NewTime(time.Now().UTC().Add(-staleAttachmentThreshold - time.Second))}},
		// Kept, as a new Mountpoint Pod might not be in the cache yet
		"mp-new": {{WorkloadPodUID: "uid-c", AttachmentTime: metav1.NewTime(time.Now().UTC())}},
	})
	c, reconciler := newReconcilerWithObjects(t, s3pa, workloadPod)
	reconciler.staleWorkloads = make(chan event.GenericEvent, 1)
	cleaner := NewStaleAttachmentCleaner(reconciler)

	assert.NoError(t, cleaner.RunCleanup(ctx))

	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(s3pa), s3pa))
	if _, ok := s3pa.Spec.MountpointS3PodAttachments["mp-gone"]; ok {
		t.Error("expected missing Mountpoint Pod to be removed from MountpointS3PodAttachment")
	}
	if _, ok := s3pa.Spec.MountpointS3PodAttachments["mp-new"]; !ok {
		t.Error("expected new Mountpoint Pod to be kept in MountpointS3PodAttachment")
	}
	select {
	case e := <-reconciler.staleWorkloads:
		assert.Equals(t, workloadPod.Name, e.Object.GetName())
	default:
		t.Error("expected workload pod of missing Mountpoint Pod to be reconciled again")
	}
}

func TestStaleAttachmentCleanerRemovesEmptyMountpointPodBeforeAnnotating(t *testing.T) {
	ctx := context.Background()
	attachments := activeAttachments()
	attachments["mp-empty"] = []crdv2.WorkloadAttachment{}
	s3pa := newS3PA("s3pa-empty-mp", attachments)
	mpPod := &corev1.Pod{Name: "mp-empty", Namespace: testPodConfig().Namespace}
	c, reconciler := newReconcilerWithObjects(t, s3pa, mpPod)
	cleaner := NewStaleAttachmentCleaner(reconciler)

	assert.NoError(t, cleaner.RunCleanup(ctx))

	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(s3pa), s3pa))
	if _, ok := s3pa.Spec.MountpointS3PodAttachments["mp-empty"]; ok {
		t.Error("expected empty Mountpoint Pod to be removed from MountpointS3PodAttachment")
	}
	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(mpPod), mpPod))
	assert.Equals(t, "true", mpPod.Annotations[mppod.AnnotationNeedsUnmount])
}

func TestStaleAttachmentCleanerAnnotatesOrphanedMountpointPods(t *testing.T) {
	ctx := context.Background()
	namespace := testPodConfig().Namespace
	old := metav1.NewTime(time.Now().UTC().Add(-staleAttachmentThreshold - time.Second))
	orphaned := &corev1.Pod{Name: "mp-orphaned", Namespace: namespace, CreationTimestamp: old}
	notOrphaned := []*corev1.Pod{
		// Referenced by the S3PodAttachment
		{Name: "mp-active", Namespace: namespace, CreationTimestamp: old},
		// Its S3PodAttachment might not be in the cache yet
		{Name: "mp-new", Namespace: namespace, CreationTimestamp: metav1.NewTime(time.Now().UTC())},
		{Name: "hr-orphaned", Namespace: namespace, CreationTimestamp: old},
		{Name: "workload", Namespace: "default", CreationTimestamp: old},
	}
	objects := []client.Object{newS3PA("s3pa-active", activeAttachments()), orphaned}
	for _, pod := range notOrphaned {
		objects = append(objects, pod)
	}
	c, reconciler := newReconcilerWithObjects(t, objects...)
	cleaner := NewStaleAttachmentCleaner(reconciler)

	assert.NoError(t, cleaner.RunCleanup(ctx))

	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(orphaned), orphaned))
	assert.Equals(t, "true", orphaned.Annotations[mppod.AnnotationNeedsUnmount])
	for _, pod := range notOrphaned {
		assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		if _, ok := pod.Annotations[mppod.AnnotationNeedsUnmount]; ok {
			t.Errorf("expected Pod %q not to be annotated", pod.Name)
		}
	}
}

func TestStaleAttachmentCleanerDoesNotAnnotateMountpointPodIfRemovalFails(t *testing.T) {
	ctx := context.Background()
	attachments := activeAttachments()
	attachments["mp-empty"] = []crdv2.WorkloadAttachment{}
	s3pa := newS3PA("s3pa-empty-mp", attachments)
	mpPod := &corev1.Pod{Name: "mp-empty", Namespace: testPodConfig().Namespace,
		CreationTimestamp: metav1.NewTime(time.Now().UTC().Add(-staleAttachmentThreshold - time.Second))}
	c := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(s3pa, mpPod).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				// A reconcile assigned a new workload to it in the meantime
				return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), nil)
			},
		}).
		Build()
	reconciler := &Reconciler{Client: c, mountpointPodConfig: testPodConfig(), s3paExpectations: newExpectations()}
	cleaner := NewStaleAttachmentCleaner(reconciler)

	assert.NoError(t, cleaner.RunCleanup(ctx))

	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(mpPod), mpPod))
	if _, ok := mpPod.Annotations[mppod.AnnotationNeedsUnmount]; ok {
		t.Error("expected Mountpoint Pod still in MountpointS3PodAttachment not to be annotated")
	}
}

func TestReconcilerRequeuesWorkloadOfMissingMountpointPod(t *testing.T) {
	// Until the stale attachment cleaner removes it, or while the cache hasn't observed that yet
	for name, tc := range map[string]struct {
		objects []client.Object
		requeue bool
	}{
		"Mountpoint Pod is missing": {requeue: Requeue},
		"Mountpoint Pod exists":     {objects: []client.Object{&corev1.Pod{Name: "mp-1", Namespace: testPodConfig().Namespace}}, requeue: DontRequeue},
	} {
		t.Run(name, func(t *testing.T) {
			workloadPod := &corev1.Pod{Name: "workload-b", Namespace: "default", UID: "uid-b"}
			s3pa := newS3PA("s3pa", map[string][]crdv2.WorkloadAttachment{
				"mp-1": {{WorkloadPodUID: "uid-b", AttachmentTime: metav1.NewTime(time.Now().UTC())}},
			})
			_, reconciler := newReconcilerWithObjects(t, append(tc.objects, s3pa)...)

			requeue, err := reconciler.handleExistingS3PodAttachment(context.Background(), workloadPod, nil, s3pa, testFilters(), mppod.DefaultPriorityClass, logr.Discard())
			assert.NoError(t, err)
			assert.Equals(t, tc.requeue, requeue)
		})
	}
}

// activeAttachments returns attachments for a workload that is too new to be considered stale, as every real S3PA has one.
func activeAttachments() map[string][]crdv2.WorkloadAttachment {
	return map[string][]crdv2.WorkloadAttachment{
		"mp-active": {{WorkloadPodUID: "active-uid", AttachmentTime: metav1.NewTime(time.Now().UTC())}},
	}
}
