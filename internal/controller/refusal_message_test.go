package controller

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// maxConditionMessage is the API server's limit on a condition's message
// (metav1.Condition, maxLength=32768).
const maxConditionMessage = 32768

// conditionMessageLimit rejects a host status write carrying a condition
// message the API server would reject, as the API server does.
func conditionMessageLimit() *interceptor.Funcs {
	return &interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if h, ok := obj.(*kdexv1alpha1.KDexHost); ok {
				for i, cond := range h.Status.Conditions {
					if len(cond.Message) > maxConditionMessage {
						return apierrors.NewInvalid(schema.GroupKind{Group: "kdex.dev", Kind: "KDexHost"}, h.Name, field.ErrorList{
							field.TooLong(field.NewPath("status", "conditions").Index(i).Child("message"), "", maxConditionMessage),
						})
					}
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}
}

// A refusal quotes what the tenant wrote, and the CRD bounds none of a
// companion's chart, repository or version, nor the host-manager version.
// Quoted whole, a 40 KB value makes a condition message the API server
// rejects: the refusal is never recorded, and the host retries with backoff
// instead of showing Degraded.
func TestReconcile_ARefusalBoundsTheTenantStringsItQuotes(t *testing.T) {
	huge := strings.Repeat("x", 40<<10)
	cases := []struct {
		name   string
		helm   *kdexv1alpha1.HelmConfig
		reason kdexv1alpha1.ConditionReason
	}{
		{
			name:   "companion chart",
			helm:   &kdexv1alpha1.HelmConfig{CompanionCharts: []kdexv1alpha1.CompanionChart{{Name: "bad", Chart: "file:///" + huge}}},
			reason: ConditionReasonCompanionChartRefused,
		},
		{
			name:   "companion repository",
			helm:   &kdexv1alpha1.HelmConfig{CompanionCharts: []kdexv1alpha1.CompanionChart{{Name: "bad", Chart: "oci://r/bad", Repository: "https://" + huge}}},
			reason: ConditionReasonCompanionChartRefused,
		},
		{
			name:   "host-manager version",
			helm:   &kdexv1alpha1.HelmConfig{HostManager: &kdexv1alpha1.HostManagerHelmConfig{Version: huge}},
			reason: ConditionReasonHostManagerChartUnsupported,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := helmHost("my-host")
			host.Finalizers = []string{hostFinalizerName}
			host.Spec.Helm = tc.helm
			r, fc := newHelmReconciler(t, NewMockHelmClient(nil), conditionMessageLimit(), host)
			createDefaultTranslation(t, fc)

			key := types.NamespacedName{Namespace: "ns", Name: "my-host"}
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			assertRefused(t, fc, tc.reason)

			got := getHost(t, fc, "my-host")
			msg := got.Status.Attributes[AttributeHelmReleaseError]
			if len(msg) >= 2048 {
				t.Errorf("refusal message is %d bytes, want under 2 KB", len(msg))
			}
			if !strings.Contains(msg, "…") {
				t.Errorf("refusal message %q does not mark the cut", msg)
			}
			if !utf8.ValidString(msg) {
				t.Errorf("refusal message is not valid UTF-8")
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, string(kdexv1alpha1.ConditionTypeDegraded))
			if cond == nil || len(cond.Message) >= 2048 {
				t.Errorf("degraded condition = %+v, want a message under 2 KB", cond)
			}
		})
	}
}

// quoteTenant quotes a string whole up to its cap, and cuts a longer one on a
// rune boundary, marking the cut.
func TestQuoteTenant(t *testing.T) {
	if got, want := quoteTenant("oci://r/c"), `"oci://r/c"`; got != want {
		t.Errorf("quoteTenant(short) = %s, want %s", got, want)
	}
	exact := strings.Repeat("a", maxQuotedTenantBytes)
	if got := quoteTenant(exact); got != `"`+exact+`"` {
		t.Errorf("quoteTenant(%d bytes) cut a string at its cap", maxQuotedTenantBytes)
	}
	// A two-byte rune straddles the cap.
	long := strings.Repeat("a", maxQuotedTenantBytes-1) + "é" + "tail"
	got := quoteTenant(long)
	if want := `"` + strings.Repeat("a", maxQuotedTenantBytes-1) + `…"`; got != want {
		t.Errorf("quoteTenant(straddling) = %s, want %s", got, want)
	}
	if !utf8.ValidString(got) {
		t.Errorf("quoteTenant cut a rune in two: %q", got)
	}
}
