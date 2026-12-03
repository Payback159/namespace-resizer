package controller

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestIsObjectAlive(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "web-abc", Namespace: "team-a"}}
	ref := func(kind, apiVersion, name string) corev1.ObjectReference {
		return corev1.ObjectReference{Kind: kind, APIVersion: apiVersion, Name: name}
	}

	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rs).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == "Rollout" {
					return apierrors.NewForbidden(schema.GroupResource{Group: "argoproj.io", Resource: "rollouts"}, key.Name, nil)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &ResourceQuotaReconciler{APIReader: reader}
	ctx := context.Background()

	if !r.isObjectAlive(ctx, ref("ReplicaSet", "apps/v1", "web-abc"), "team-a") {
		t.Error("an existing ReplicaSet must be alive")
	}
	if r.isObjectAlive(ctx, ref("ReplicaSet", "apps/v1", "gone"), "team-a") {
		t.Error("a deleted ReplicaSet must not be alive")
	}
	// No RBAC for the kind: keep the shortage instead of dropping it.
	if !r.isObjectAlive(ctx, ref("Rollout", "argoproj.io/v1alpha1", "web"), "team-a") {
		t.Error("an object that cannot be checked must count as alive")
	}
}
