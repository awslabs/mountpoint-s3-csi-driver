// Package watcher provides utilities for watching Mountpoint Pods in the cluster.
package watcher

import (
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// ErrCacheDesync returned when the Pod informer cache failed to synchronize within the specified timeout.
var ErrCacheDesync = errors.New("mppod/watcher: failed to sync pod informer cache within the timeout")

// Watcher provides functionality to watch Mountpoint Pods in the cluster.
// It uses the Kubernetes informer to watch and cache Pod events.
type Watcher struct {
	informer cache.SharedIndexInformer
	lister   listerv1.PodNamespaceLister
}

// New creates a new [Watcher] with the given Kubernetes client, Mountpoint Pod namespace, and resync duration.
func New(client kubernetes.Interface, namespace, nodeName string, defaultResync time.Duration) *Watcher {
	factory := informers.NewSharedInformerFactoryWithOptions(
		client,
		defaultResync,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", nodeName).String()
		}),
	)
	informer := factory.Core().V1().Pods().Informer()
	lister := factory.Core().V1().Pods().Lister().Pods(namespace)
	return &Watcher{informer, lister}
}

// Start begins watching for Pod events in the cluster.
// It returns [ErrCacheDesync] if the informer cache fails to sync before [stopCh] is cancalled.
// The provided [stopCh] can be used to stop the watching process.
func (w *Watcher) Start(stopCh <-chan struct{}) error {
	go w.informer.Run(stopCh)
	if !cache.WaitForCacheSync(stopCh, w.informer.HasSynced) {
		return ErrCacheDesync
	}
	return nil
}

// Get returns pod from watcher's cache.
func (w *Watcher) Get(name string) (*corev1.Pod, error) {
	return w.lister.Get(name)
}

// List returns all pods from watcher's cache.
func (w *Watcher) List() ([]*corev1.Pod, error) {
	return w.lister.List(labels.Everything())
}

// AddEventHandler adds pod event handler.
func (w *Watcher) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return w.informer.AddEventHandler(handler)
}
