package controller

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// staleLegacyRBACCondition is the condition a pre-release-B operator left on
// the hosts it reconciled, as found on them.
func staleLegacyRBACCondition() metav1.Condition {
	return metav1.Condition{
		Type:               "LegacyRBACPresent",
		Status:             metav1.ConditionUnknown,
		Reason:             "LegacyRBACReadFailed",
		Message:            `failed to read legacy ClusterRole "kdex-host-manager-my-host": forbidden`,
		LastTransitionTime: metav1.Now(),
	}
}

// statusWrites counts the host status patches that change something: a merge
// patch of "{}" is no write at all.
type statusWrites struct{ n int }

func (w *statusWrites) funcs() *interceptor.Funcs {
	return &interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*kdexv1alpha1.KDexHost); ok {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				if string(data) != "{}" {
					w.n++
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}
}

// newLegacyConditionReconciler builds a reconciler over "my-host", holding its
// finalizer and carrying conditions, that counts its status writes.
func newLegacyConditionReconciler(t *testing.T, conditions ...metav1.Condition) (*KDexHostReconciler, client.Client, *statusWrites) {
	t.Helper()
	host := helmHost("my-host")
	host.Finalizers = []string{hostFinalizerName}
	host.Status.Conditions = conditions
	writes := &statusWrites{}
	r, fc := newHelmReconciler(t, NewMockHelmClient(nil), writes.funcs(), host)
	createDefaultTranslation(t, fc)
	return r, fc, writes
}

// reconcileUntilQuiet reconciles the host until a pass writes nothing to its
// status, and fails if none does within a few passes.
func reconcileUntilQuiet(t *testing.T, r *KDexHostReconciler, writes *statusWrites) {
	t.Helper()
	key := types.NamespacedName{Namespace: "ns", Name: "my-host"}
	for range 5 {
		before := writes.n
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		awaitNoHelmRun(t, r, key)
		if writes.n == before {
			return
		}
	}
	t.Fatalf("the host's status was still written after 5 passes (%d writes)", writes.n)
}

// Release B removed the legacy-RBAC code, and with it whatever kept the
// LegacyRBACPresent condition current; hosts reconciled before it still carry
// one. A reconcile drops it.
func TestReconcile_DropsTheStaleLegacyRBACCondition(t *testing.T) {
	r, fc, _ := newLegacyConditionReconciler(t, staleLegacyRBACCondition())
	key := types.NamespacedName{Namespace: "ns", Name: "my-host"}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	awaitNoHelmRun(t, r, key)
	if cond := meta.FindStatusCondition(getHost(t, fc, "my-host").Status.Conditions, "LegacyRBACPresent"); cond != nil {
		t.Errorf("the host still carries %+v after a reconcile", cond)
	}
}

// Dropping the condition writes status only when there is one to drop: a host
// without it settles to passes that write nothing, as does one that had it,
// once it is gone.
func TestReconcile_DroppingTheLegacyRBACConditionAddsNoSteadyStateWrite(t *testing.T) {
	t.Run("never had it", func(t *testing.T) {
		r, _, writes := newLegacyConditionReconciler(t)
		reconcileUntilQuiet(t, r, writes)
	})
	t.Run("had it", func(t *testing.T) {
		r, fc, writes := newLegacyConditionReconciler(t, staleLegacyRBACCondition())
		reconcileUntilQuiet(t, r, writes)
		if cond := meta.FindStatusCondition(getHost(t, fc, "my-host").Status.Conditions, "LegacyRBACPresent"); cond != nil {
			t.Errorf("the host still carries %+v", cond)
		}
	})
}
