package lock

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestLeaseName_NoCollision pins the finding that "state-<ns>-<quota>" gave
// namespace "team-a" quota "compute" and namespace "team" quota "a-compute"
// one shared lease, and so one shared PR lock, window and cooldowns.
func TestLeaseName_NoCollision(t *testing.T) {
	g := NewWithT(t)
	locker, _ := newStateLocker()
	ctx := context.Background()

	g.Expect(locker.getLeaseName("team-a", "compute")).
		NotTo(Equal(locker.getLeaseName("team", "a-compute")))

	g.Expect(locker.MutateState(ctx, "team-a", "compute", func(s *State) { s.PRID = 1 })).To(Succeed())
	state, err := locker.GetState(ctx, "team", "a-compute")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.PRID).To(Equal(0))
}

func TestLeaseName_LongNamesStayValid(t *testing.T) {
	g := NewWithT(t)
	locker, _ := newStateLocker()
	ns := strings.Repeat("n", 63)
	quota := strings.Repeat("q", 253)

	name := locker.getLeaseName(ns, quota)
	g.Expect(validation.IsDNS1123Subdomain(name)).To(BeEmpty())
	g.Expect(name).NotTo(Equal(locker.getLeaseName(ns, quota+"x")))

	// Lease creation must not fail on the 63-character label value limit.
	g.Expect(locker.MutateState(context.Background(), ns, quota, func(s *State) { s.PRID = 3 })).To(Succeed())
}

func createLegacyLease(g *WithT, c client.Client, name, ownerNS, ownerQuota string) {
	holder := "pr-42"
	g.Expect(c.Create(context.Background(), &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   ControllerNamespace,
			Labels:      map[string]string{labelTargetNS: ownerNS, labelQuota: ownerQuota, labelManagedBy: managedByValue},
			Annotations: map[string]string{AnnotationPRDirection: "shrink"},
		},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder},
	})).To(Succeed())
}

// TestLegacyLease_IsMigrated verifies that state written under the old name
// is read before and carried over on the first write, so an upgrade loses
// neither the PR lock nor cooldowns.
func TestLegacyLease_IsMigrated(t *testing.T) {
	g := NewWithT(t)
	locker, c := newStateLocker()
	ctx := context.Background()
	createLegacyLease(g, c, "state-team-a-compute", "team-a", "compute")

	state, err := locker.GetState(ctx, "team-a", "compute")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.PRID).To(Equal(42))

	g.Expect(locker.MutateState(ctx, "team-a", "compute", func(s *State) { s.Window = "{}" })).To(Succeed())

	state, err = locker.GetState(ctx, "team-a", "compute")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.PRID).To(Equal(42))
	g.Expect(state.PRDirection).To(Equal("shrink"))
	g.Expect(state.Window).To(Equal("{}"))

	var legacy coordinationv1.Lease
	err = c.Get(ctx, client.ObjectKey{Name: "state-team-a-compute", Namespace: ControllerNamespace}, &legacy)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the legacy lease must be removed once migrated")
}

// TestLegacyLease_ForeignOwnerIsIgnored covers the colliding pair: the legacy
// lease "state-team-a-compute" belongs to namespace "team-a", so namespace
// "team" quota "a-compute" must neither read nor take it over.
func TestLegacyLease_ForeignOwnerIsIgnored(t *testing.T) {
	g := NewWithT(t)
	locker, c := newStateLocker()
	ctx := context.Background()
	createLegacyLease(g, c, "state-team-a-compute", "team-a", "compute")

	state, err := locker.GetState(ctx, "team", "a-compute")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.PRID).To(Equal(0))

	g.Expect(locker.MutateState(ctx, "team", "a-compute", func(s *State) { s.Window = "{}" })).To(Succeed())
	state, err = locker.GetState(ctx, "team", "a-compute")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.PRID).To(Equal(0))

	// The rightful owner still finds its state.
	state, err = locker.GetState(ctx, "team-a", "compute")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.PRID).To(Equal(42))
}

// TestMutateState_RetriesOnUpdateConflict verifies that a transient
// optimistic-concurrency conflict is retried instead of failing the caller.
func TestMutateState_RetriesOnUpdateConflict(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	_ = coordinationv1.AddToScheme(scheme)

	var updateCalls int32
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if atomic.AddInt32(&updateCalls, 1) == 1 {
					gr := schema.GroupResource{Group: coordinationv1.GroupName, Resource: "leases"}
					return apierrors.NewConflict(gr, obj.GetName(), nil)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	locker := NewLeaseLocker(c)
	ctx := context.Background()

	g.Expect(locker.MutateState(ctx, testNamespace, testQuotaName, func(s *State) { s.PRID = 99 })).To(Succeed())
	g.Expect(atomic.LoadInt32(&updateCalls)).To(BeNumerically(">=", 2))

	state, err := locker.GetState(ctx, testNamespace, testQuotaName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.PRID).To(Equal(99))
}
