package lock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// The namespace where the controller runs and stores leases
	ControllerNamespace = "namespace-resizer-system"
	// AnnotationLastModified stores the timestamp of the last successful resize action
	AnnotationLastModified = "resizer.io/last-modified"
	// AnnotationLastGrow stores when the controller last proposed a growth.
	AnnotationLastGrow = "resizer.io/last-grow"
	// AnnotationLastShrink stores when the controller last proposed, closed or
	// expired a shrink. It drives the shrink cooldown gate.
	AnnotationLastShrink = "resizer.io/last-shrink"
	// AnnotationPRDirection records whether the open PR grows or shrinks.
	AnnotationPRDirection = "resizer.io/pr-direction"
	// AnnotationWindow stores the JSON-encoded observation window.
	AnnotationWindow = "resizer.io/observation-window"

	// Lease label keys/value used to identify resizer-managed state leases.
	labelManagedBy = "app.kubernetes.io/managed-by"
	labelTargetNS  = "resizer.io/target-ns"
	labelQuota     = "resizer.io/quota"
	managedByValue = "namespace-resizer"
)

// managedLeaseLabels returns the labels applied to every resizer-managed lease.
func managedLeaseLabels(targetNS, quotaName string) map[string]string {
	labels := map[string]string{
		labelTargetNS:  targetNS,
		labelManagedBy: managedByValue,
	}
	// A quota name may be up to 253 characters, a label value only 63; an
	// over-long value would make every Create of this lease fail.
	if len(validation.IsValidLabelValue(quotaName)) == 0 {
		labels[labelQuota] = quotaName
	}
	return labels
}

type LeaseLocker struct {
	client client.Client
}

func NewLeaseLocker(c client.Client) *LeaseLocker {
	return &LeaseLocker{client: c}
}

// getLeaseName returns the name of the persistent state lease for a quota.
// A namespace name cannot contain ".", so the first "." unambiguously ends
// it — unlike the legacy "-" separator, under which namespace "team-a" quota
// "compute" and namespace "team" quota "a-compute" shared one lease. Names
// beyond the 253-character limit fall back to a hash.
func (l *LeaseLocker) getLeaseName(targetNS, quotaName string) string {
	name := "state-" + targetNS + "." + quotaName
	if len(name) <= validation.DNS1123SubdomainMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(targetNS + "/" + quotaName))
	return "state-" + hex.EncodeToString(sum[:16])
}

// legacyLeaseName is the name leases had before getLeaseName became
// collision-free. It is only ever read, to carry existing state over.
func legacyLeaseName(targetNS, quotaName string) string {
	return fmt.Sprintf("state-%s-%s", targetNS, quotaName)
}

// getLegacyLease returns the pre-migration lease of this quota, or nil if
// there is none. A legacy lease is only trusted when its labels name exactly
// this namespace and quota: its name alone may belong to a colliding pair.
func (l *LeaseLocker) getLegacyLease(ctx context.Context, targetNS, quotaName string) (*coordinationv1.Lease, error) {
	var lease coordinationv1.Lease
	key := client.ObjectKey{Name: legacyLeaseName(targetNS, quotaName), Namespace: ControllerNamespace}
	if err := l.client.Get(ctx, key, &lease); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if lease.Labels[labelTargetNS] != targetNS || lease.Labels[labelQuota] != quotaName {
		return nil, nil
	}
	return &lease, nil
}

// ensureLeaseExists creates the persistent lease if it does not already exist.
func (l *LeaseLocker) ensureLeaseExists(ctx context.Context, leaseName, targetNS, quotaName string) error {
	var lease coordinationv1.Lease
	err := l.client.Get(ctx, client.ObjectKey{Name: leaseName, Namespace: ControllerNamespace}, &lease)
	if err == nil {
		return nil
	}
	if !errors.IsNotFound(err) {
		return err
	}

	lease = coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      leaseName,
			Namespace: ControllerNamespace,
			Labels:    managedLeaseLabels(targetNS, quotaName),
		},
	}
	// Carry over the state of a pre-migration lease, so PR lock, cooldowns
	// and observation window survive the rename.
	legacy, err := l.getLegacyLease(ctx, targetNS, quotaName)
	if err != nil {
		return err
	}
	if legacy != nil {
		lease.Annotations = legacy.Annotations
		lease.Spec.HolderIdentity = legacy.Spec.HolderIdentity
	}
	if err := l.client.Create(ctx, &lease); err != nil {
		if errors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	if legacy != nil {
		if err := l.client.Delete(ctx, legacy); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
