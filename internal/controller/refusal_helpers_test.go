package controller

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
)

// unparsableValues is host-manager values no YAML decoder accepts: a host
// carrying them fails any build of its chart spec.
const unparsableValues = "not: [yaml"

// The refusal check needs only the effective host-manager version. It must
// not build the chart spec -- a configuration encode and two values decodes --
// which computeHelmReleaseHash has just built on the same reconcile: a host
// whose values cannot be decoded is still decided on its version alone.
func TestCheckHelmRefusal_DecidesTheVersionWithoutBuildingTheChartSpec(t *testing.T) {
	r := hashReconciler(t)
	cfg := r.GetConfigurationCopy()
	cfg.HostDefault.Chart.Version = "0.32.0"
	r.SetConfiguration(cfg)

	cases := []struct {
		name    string
		pin     string
		refused bool
	}{
		{name: "an unsupported pin", pin: "0.33.0", refused: true},
		{name: "the unsupported cluster default", pin: "", refused: true},
		{name: "a supported pin over the default", pin: MinHostManagerChartVersion, refused: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := baseHost()
			host.Spec.Helm = &kdexv1alpha1.HelmConfig{HostManager: &kdexv1alpha1.HostManagerHelmConfig{Version: tc.pin, Values: unparsableValues}}
			err := r.checkHelmRefusal(host)
			var refusal *refusalError
			switch {
			case tc.refused && !errors.As(err, &refusal):
				t.Errorf("checkHelmRefusal = %v, want a refusal", err)
			case !tc.refused && err != nil:
				t.Errorf("checkHelmRefusal = %v, want nil", err)
			}
		})
	}
}

// A refused host looks the same whether Reconcile found the refusal or the
// helm run did: Degraded, not Progressing, not Ready, under the refusal's
// reason.
func TestSetHelmOutcome_ARefusalSetsTheRefusedConditions(t *testing.T) {
	host := baseHost()
	host.Status.Attributes = map[string]string{}
	kdexv1alpha1.SetConditions(&host.Status.Conditions, kdexv1alpha1.ConditionStatuses{Ready: metav1.ConditionTrue},
		kdexv1alpha1.ConditionReasonReconcileSuccess, "ready")

	setHelmOutcome(host, "hash", "test", refused(ConditionReasonCompanionChartRefused, "refused"))

	for _, want := range []struct {
		typ    kdexv1alpha1.ConditionType
		status metav1.ConditionStatus
	}{
		{kdexv1alpha1.ConditionTypeDegraded, metav1.ConditionTrue},
		{kdexv1alpha1.ConditionTypeProgressing, metav1.ConditionFalse},
		{kdexv1alpha1.ConditionTypeReady, metav1.ConditionFalse},
	} {
		cond := meta.FindStatusCondition(host.Status.Conditions, string(want.typ))
		if cond == nil || cond.Status != want.status || cond.Reason != string(ConditionReasonCompanionChartRefused) {
			t.Errorf("%s = %+v, want %s under %s", want.typ, cond, want.status, ConditionReasonCompanionChartRefused)
		}
	}
}
