// `aws-s3-csi-controller` is the entrypoint binary for the CSI Driver's controller component.
// It cleans up after the V2 Mountpoint Pods left on a cluster upgraded from V2: it prunes stale MountpointS3PodAttachments,
// deletes completed Mountpoint Pods and removes leftover Headroom Pods. It never creates Pods.
// It doesn't implement CSI's controller service as of today.
//
// TODO: When dynamic provisioning is added, the chart will deploy the controller whatever supportLegacyPodMounts is, so
// gate the V2 cleanup on supportLegacyPodMounts here then.
//
// See /docs/ARCHITECTURE.md for more details.
package main

import (
	"flag"
	"os"

	"github.com/awslabs/mountpoint-s3-csi-driver/cmd/aws-s3-csi-controller/csicontroller"
	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"
)

var mountpointNamespace = flag.String("mountpoint-namespace", os.Getenv("MOUNTPOINT_NAMESPACE"), "Namespace of the V2 Mountpoint Pods to clean up.")
var removeHeadroomSchedulingGate = flag.Bool("remove-headroom-scheduling-gate", os.Getenv("REMOVE_HEADROOM_SCHEDULING_GATE") == "true", "Remove V2's headroom scheduling gate from Pods that still carry it.")

var (
	scheme = runtime.NewScheme()
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(crdv2.AddToScheme(scheme))
}

func main() {
	flag.Parse()

	logf.SetLogger(zap.New())

	log := logf.Log.WithName(csicontroller.Name)
	conf := config.GetConfigOrDie()

	mgrOpts := manager.Options{Scheme: scheme}
	csicontroller.ConfigureLeaderElection(&mgrOpts)

	mgr, err := manager.New(conf, mgrOpts)
	if err != nil {
		log.Error(err, "Failed to create a new manager")
		os.Exit(1)
	}

	if err := crdv2.SetupManagerIndices(mgr); err != nil {
		log.Error(err, "Failed to setup field indexers")
		os.Exit(1)
	}

	// A single periodic cleaner drains what V2 Mountpoint Pods leave behind: it prunes stale S3PA attachments, deletes
	// completed Mountpoint Pods and removes leftover Headroom Pods, but never spawns new ones. The chart only deploys the
	// controller with supportLegacyPodMounts, so there is always something to drain.
	log.Info("Running controller in drain-only mode")
	cleaner := csicontroller.NewDrainStaleAttachmentCleaner(mgr.GetClient(), *mountpointNamespace)
	if err := cleaner.SetupWithManager(mgr); err != nil {
		log.Error(err, "Failed to add drain-only stale attachment cleaner to manager")
		os.Exit(1)
	}

	// V3 has no Headroom Pods. With experimental.reserveHeadroomForMountpointPods set, it removes V2's headroom
	// scheduling gate from Pods that still carry it, for example from Deployments written for V2, which would
	// otherwise stay SchedulingGated.
	if *removeHeadroomSchedulingGate {
		if err := csicontroller.NewHeadroomGateRemover(mgr.GetClient()).SetupWithManager(mgr); err != nil {
			log.Error(err, "Failed to add headroom scheduling gate remover to manager")
			os.Exit(1)
		}
	}

	if err := mgr.Start(signals.SetupSignalHandler()); err != nil {
		log.Error(err, "Failed to start manager")
		os.Exit(1)
	}
}
