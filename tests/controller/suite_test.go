package controller_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/kubectl/pkg/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// Namespace of the V2 Mountpoint Pods. The tests also put the controller's leader-election Lease there.
const mountpointNamespace = "mount-s3"

// Since most things are eventually consistent in the control plane,
// we need to use `Eventually` Ginkgo construct to wait for updates to applied,
// these timeouts should be good default for most use-cases.
const defaultWaitTimeout = 5 * time.Second
const defaultWaitRetryPeriod = 100 * time.Millisecond

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	crdv2.AddToScheme(scheme.Scheme)
})

func createClient() (*envtest.Environment, *rest.Config, client.Client) {
	env := &envtest.Environment{
		CRDInstallOptions: envtest.CRDInstallOptions{
			Paths: []string{"../crd/mountpoints3podattachments-crd.yaml"},
		},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	restCfg, err := env.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(restCfg).NotTo(BeNil())

	apiClient, err := client.New(restCfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(apiClient).NotTo(BeNil())
	return env, restCfg, apiClient
}

func bootstrapCluster(ctx context.Context, client client.Client) {
	GinkgoHelper()

	createMountpointNamespace(ctx, client)
}

// createMountpointNamespace creates Mountpoint namespace in the control plane.
func createMountpointNamespace(ctx context.Context, client client.Client) {
	By(fmt.Sprintf("Creating Mountpoint namespace %q", mountpointNamespace))
	namespace := &corev1.Namespace{Name: mountpointNamespace}
	Expect(client.Create(ctx, namespace)).To(Succeed())
	waitForObjectWithClient(ctx, client, namespace)
}

func waitForObjectWithClient[Obj client.Object](ctx context.Context, client client.Client, obj Obj, verifiers ...func(Gomega, Obj)) {
	GinkgoHelper()

	key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	Eventually(func(g Gomega) {
		g.Expect(client.Get(ctx, key, obj)).To(Succeed())
		for _, verifier := range verifiers {
			verifier(g, obj)
		}
	}, defaultWaitTimeout, defaultWaitRetryPeriod).Should(Succeed())
}
