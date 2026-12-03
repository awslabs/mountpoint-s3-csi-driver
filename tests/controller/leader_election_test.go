package controller_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/kubectl/pkg/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/awslabs/mountpoint-s3-csi-driver/cmd/aws-s3-csi-controller/csicontroller"
	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
)

// These tests check that leader election allows us to stay consistent with multiple controllers.

// Shortened leader-election timings so the failover spec settles in seconds rather than the
// controller-runtime defaults (15s/10s/2s), keeping the suite fast.
const (
	leaseDuration = 4 * time.Second
	renewDeadline = 3 * time.Second
	retryPeriod   = 1 * time.Second
)

// Leader election is eventually consistent, so use longer timers.
const (
	electionTimeout = 30 * time.Second
	pollInterval    = 200 * time.Millisecond
)

const (
	managerAIdentity = "manager-a"
	managerBIdentity = "manager-b"
)

const (
	// the latest a new leader can be elected
	latestAcquire = leaseDuration + 2*retryPeriod

	// the soonest the lease can expire after the leader is cancelled
	expiryFloor = leaseDuration - renewDeadline
	// Defined loosely - this prevents tests from hanging.
	expiryCeiling = 2 * latestAcquire
)

var _ = Describe("Leader Election", func() {
	var (
		env       *envtest.Environment
		restCfg   *rest.Config
		apiClient client.Client
		// ctx is the parent context for every manager a spec starts; cancelling it in AfterEach
		// stops any manager the spec did not stop itself.
		ctx          context.Context
		cancel       context.CancelFunc
		managerDones []<-chan struct{}
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		managerDones = nil

		By("Bootstrapping a dedicated envtest environment for the leader-election spec")
		env, restCfg, apiClient = createClient()
		bootstrapCluster(ctx, apiClient)
	})

	AfterEach(func() {
		By("Tearing down the leader-election envtest environment")
		cancel()
		// Wait for everything to be cancelled before moving to the next test.
		for _, done := range managerDones {
			Eventually(done, electionTimeout, pollInterval).Should(BeClosed())
		}
		Expect(env.Stop()).To(Succeed())
	})

	It("creates a Lease held by exactly one of two managers", func() {
		_, done1 := startManager(ctx, restCfg, managerAIdentity, true)
		_, done2 := startManager(ctx, restCfg, managerBIdentity, true)
		managerDones = append(managerDones, done1, done2)

		By("Waiting for one of the two managers to hold the Lease")
		waitForLeaseHolder(ctx, apiClient, managerAIdentity, managerBIdentity)
	})

	It("fails over to the standby manager when the leader's context is cancelled", func() {
		cancelA, doneA := startManager(ctx, restCfg, managerAIdentity, true)
		cancelB, doneB := startManager(ctx, restCfg, managerBIdentity, true)
		managerDones = append(managerDones, doneA, doneB)
		cancels := map[string]context.CancelFunc{managerAIdentity: cancelA, managerBIdentity: cancelB}

		By("Waiting for an initial leader and recording its identity and the transition count")
		initialHolder := waitForLeaseHolder(ctx, apiClient, managerAIdentity, managerBIdentity)
		standby := managerBIdentity
		if initialHolder == managerBIdentity {
			standby = managerAIdentity
		}

		// Verify a transition happens to the standby after cancelling the initial holder.
		By("Cancelling the leader's context to release its Lease (LeaderElectionReleaseOnCancel)")
		transitionLeaseHolder(ctx, apiClient, cancels[initialHolder], standby)
	})

	It("fails over only after the lease expires when the leader cannot release it", func() {
		cancelA, doneA := startManager(ctx, restCfg, managerAIdentity, false)
		cancelB, doneB := startManager(ctx, restCfg, managerBIdentity, false)
		managerDones = append(managerDones, doneA, doneB)
		cancels := map[string]context.CancelFunc{managerAIdentity: cancelA, managerBIdentity: cancelB}

		By("Waiting for an initial leader and recording the transition count")
		initialHolder := waitForLeaseHolder(ctx, apiClient, managerAIdentity, managerBIdentity)
		standby := managerBIdentity
		if initialHolder == managerBIdentity {
			standby = managerAIdentity
		}

		// Verify a transition happens to the standby after the initial holder is cancelled.
		transitionsBefore := leaseTransitions(ctx, apiClient)
		By("Cancelling the leader WITHOUT releasing the lease, forcing the standby to wait out expiry")
		cancels[initialHolder]()
		By("Asserting the standby does NOT take over before the lease can expire (lower bound)")
		Consistently(func(g Gomega) {
			g.Expect(leaseHolderIdentity(ctx, apiClient)).To(Equal(initialHolder))
		}, expiryFloor, pollInterval).Should(Succeed())
		By("Asserting the standby then acquires within expiryCeiling (upper bound)")
		Eventually(func(g Gomega) {
			g.Expect(leaseHolderIdentity(ctx, apiClient)).To(Equal(standby), "the standby should acquire the expired lease")
		}, expiryCeiling, pollInterval).Should(Succeed())
		By("Asserting the Lease recorded exactly one new transition")
		Expect(leaseTransitions(ctx, apiClient)).To(Equal(transitionsBefore + 1))
	})
})

func startManager(parent context.Context, cfg *rest.Config, identity string, releaseOnCancel bool) (context.CancelFunc, <-chan struct{}) {
	GinkgoHelper()

	mgr := buildManager(cfg, leaderElectionConfigurer(cfg, identity, releaseOnCancel))
	return runManager(parent, mgr)
}

func buildManager(cfg *rest.Config, configure func(*manager.Options)) manager.Manager {
	GinkgoHelper()

	opts := manager.Options{
		Scheme: scheme.Scheme,
		// Disable the metrics server; two managers in one process would otherwise contend for the
		// same port.
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		LeaderElectionNamespace: mountpointNamespace,
	}
	configure(&opts)

	mgr, err := manager.New(cfg, opts)
	Expect(err).NotTo(HaveOccurred())
	Expect(crdv2.SetupManagerIndices(mgr)).To(Succeed())

	cleaner := csicontroller.NewDrainStaleAttachmentCleaner(mgr.GetClient(), mountpointNamespace)
	Expect(cleaner.SetupWithManager(mgr)).To(Succeed())

	return mgr
}

// start a new context to run a manager in. Return a cancellation function, and a channel which closes when complete.
func runManager(parent context.Context, mgr manager.Manager) (context.CancelFunc, <-chan struct{}) {
	GinkgoHelper()

	mgrCtx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		if err := mgr.Start(mgrCtx); err != nil && !errors.Is(err, context.Canceled) {
			Expect(err).NotTo(HaveOccurred(), "manager exited with an unexpected error")
		}
	}()

	return cancel, done
}

func leaderElectionConfigurer(cfg *rest.Config, identity string, releaseOnCancel bool) func(*manager.Options) {
	GinkgoHelper()

	clientset, err := kubernetes.NewForConfig(cfg)
	Expect(err).NotTo(HaveOccurred())
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: csicontroller.Name, Namespace: mountpointNamespace},
		Client:     clientset.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
	}

	return func(opts *manager.Options) {
		csicontroller.ConfigureLeaderElection(opts)
		csicontroller.SetLeaderElectionTimings(opts, leaseDuration, renewDeadline, retryPeriod)
		opts.LeaderElectionReleaseOnCancel = releaseOnCancel
		opts.LeaderElectionResourceLockInterface = lock
	}
}

func transitionLeaseHolder(ctx context.Context, c client.Client, cancelInitialHolder context.CancelFunc, expectedNewHolder string) {
	transitionsBefore := leaseTransitions(ctx, c)
	cancelInitialHolder()
	By("Asserting leadership transfers to the named standby")
	waitForLeaseHolder(ctx, c, expectedNewHolder)
	By("Asserting the Lease recorded exactly one new transition")
	Expect(leaseTransitions(ctx, c)).To(Equal(transitionsBefore + 1))
}

// leaseHolderIdentity returns the current leaseholder without waiting for it.
func leaseHolderIdentity(ctx context.Context, c client.Client) string {
	GinkgoHelper()
	lease, err := getLease(ctx, c)
	Expect(err).NotTo(HaveOccurred())
	return *lease.Spec.HolderIdentity
}

// waitForLeaseHolder waits until the leader-election Lease is held by a known manager.
func waitForLeaseHolder(ctx context.Context, c client.Client, identities ...string) string {
	GinkgoHelper()

	var holder string
	Eventually(func(g Gomega) {
		lease, err := getLease(ctx, c)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(lease.Spec.HolderIdentity).NotTo(BeNil())
		g.Expect(*lease.Spec.HolderIdentity).To(BeElementOf(identities), "lease should be held by a known manager")
		holder = *lease.Spec.HolderIdentity
	}, electionTimeout, pollInterval).Should(Succeed())

	return holder
}

// leaseTransitions returns how many times the lease has changed owner.
func leaseTransitions(ctx context.Context, c client.Client) int32 {
	GinkgoHelper()
	lease, err := getLease(ctx, c)
	Expect(err).NotTo(HaveOccurred())
	if lease.Spec.LeaseTransitions == nil {
		return 0
	}
	return *lease.Spec.LeaseTransitions
}

// getLease reads the leader-election Lease created by controller-runtime.
func getLease(ctx context.Context, c client.Client) (*coordinationv1.Lease, error) {
	lease := &coordinationv1.Lease{}
	err := c.Get(ctx, client.ObjectKey{Name: csicontroller.Name, Namespace: mountpointNamespace}, lease)
	return lease, err
}
