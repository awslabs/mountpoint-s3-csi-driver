package csicontroller

import (
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// CacheOptions returns the cache options for the controller's manager.
//
// The controller watches every Pod in the cluster, so its informer cache holds a copy of each one, and its memory
// grows with the number of Pods in the cluster. We strip `managedFields` from every cached object: the controller
// never reads them, and they can take up a large part of each object.
func CacheOptions() cache.Options {
	return cache.Options{
		DefaultTransform: cache.TransformStripManagedFields(),
	}
}
