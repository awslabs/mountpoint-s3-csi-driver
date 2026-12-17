package csicontroller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

func TestTeardownDoesNotLeaveWorkloadOnMountpointPodThatNeedsUnmount(t *testing.T) {
	// A workload assigned from a stale cache while its Mountpoint Pod is torn down
	const s3paName, mpPodName = "s3pa", "mp-x"
	staleTime := metav1.NewTime(time.Now().UTC().Add(-staleAttachmentThreshold - time.Second))

	for name, teardown := range map[string]func(ctx context.Context, r *Reconciler, c client.Client) error{
		"reconciler removes the last workload": func(ctx context.Context, r *Reconciler, c client.Client) error {
			for range 5 {
				s3pa := &crdv2.MountpointS3PodAttachment{}
				if err := c.Get(ctx, client.ObjectKey{Name: s3paName}, s3pa); apierrors.IsNotFound(err) {
					return nil
				} else if err != nil {
					return err
				}
				requeue, err := r.removeWorkloadFromS3PodAttachment(ctx, s3pa, "uid-a", testFilters(), logr.Discard())
				if err != nil || requeue == DontRequeue {
					return err
				}
			}
			return errors.New("still requeuing")
		},
		"stale cleaner removes the last workload": func(ctx context.Context, r *Reconciler, c client.Client) error {
			return NewStaleAttachmentCleaner(r).RunCleanup(ctx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mpPod := &corev1.Pod{Name: mpPodName, Namespace: testPodConfig().Namespace}
			s3pa := newS3PA(s3paName, map[string][]crdv2.WorkloadAttachment{
				mpPodName: {{WorkloadPodUID: "uid-a", AttachmentTime: staleTime}},
			})

			// The newest S3PA still listing the Mountpoint Pod, as cached by a concurrent reconcile of workload B
			var lastWithX *crdv2.MountpointS3PodAttachment
			workloadBJoined := false
			workloadBArrives := func(ctx context.Context, c client.WithWatch) {
				if workloadBJoined {
					return
				}
				workloadBJoined = true
				b := lastWithX.DeepCopy()
				b.Spec.MountpointS3PodAttachments[mpPodName] = append(b.Spec.MountpointS3PodAttachments[mpPodName],
					crdv2.WorkloadAttachment{WorkloadPodUID: "uid-b", AttachmentTime: metav1.NewTime(time.Now().UTC())})
				_ = c.Update(ctx, b) // Either outcome is legal, a conflict just means B is requeued
			}
			c := fake.NewClientBuilder().
				WithScheme(testScheme()).
				WithObjects(mpPod, s3pa).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						// Workload B arrives when the Mountpoint Pod is annotated
						if pod, ok := obj.(*corev1.Pod); ok && pod.Name == mpPodName {
							workloadBArrives(ctx, c)
						}
						if err := c.Update(ctx, obj, opts...); err != nil {
							return err
						}
						if s, ok := obj.(*crdv2.MountpointS3PodAttachment); ok {
							if _, ok := s.Spec.MountpointS3PodAttachments[mpPodName]; ok {
								lastWithX = s.DeepCopy()
							}
						}
						return nil
					},
				}).
				Build()
			lastWithX = &crdv2.MountpointS3PodAttachment{}
			assert.NoError(t, c.Get(ctx, client.ObjectKey{Name: s3paName}, lastWithX))
			r := &Reconciler{Client: c, mountpointPodConfig: testPodConfig(), s3paExpectations: newExpectations()}

			assert.NoError(t, teardown(ctx, r, c))
			assert.Equals(t, true, workloadBJoined)

			assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(mpPod), mpPod))
			if mpPod.Annotations[mppod.AnnotationNeedsUnmount] != "true" {
				t.Fatalf("expected Mountpoint Pod to be annotated %q", mppod.AnnotationNeedsUnmount)
			}
			current := &crdv2.MountpointS3PodAttachment{}
			if err := c.Get(ctx, client.ObjectKey{Name: s3paName}, current); err == nil {
				if attachments, ok := current.Spec.MountpointS3PodAttachments[mpPodName]; ok {
					t.Fatalf("Mountpoint Pod is annotated %q but MountpointS3PodAttachment still assigns it %v",
						mppod.AnnotationNeedsUnmount, attachments)
				}
			} else if !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		})
	}
}
