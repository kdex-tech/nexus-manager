package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kdex-tech/nexus-manager/internal/utils"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// refusedHostCase is a host spec the operator refuses before any Helm call,
// and the edit that clears the refusal.
type refusedHostCase struct {
	name   string
	helm   func() *kdexv1alpha1.HelmConfig
	reason kdexv1alpha1.ConditionReason
	fix    func(*kdexv1alpha1.HelmConfig)
}

func refusedHostCases() []refusedHostCase {
	return []refusedHostCase{
		{
			name: "unsupported host-manager chart",
			helm: func() *kdexv1alpha1.HelmConfig {
				return &kdexv1alpha1.HelmConfig{HostManager: &kdexv1alpha1.HostManagerHelmConfig{Version: "0.32.0"}}
			},
			reason: ConditionReasonHostManagerChartUnsupported,
			fix:    func(h *kdexv1alpha1.HelmConfig) { h.HostManager.Version = MinHostManagerChartVersion },
		},
		{
			name: "refused companion",
			helm: func() *kdexv1alpha1.HelmConfig {
				return &kdexv1alpha1.HelmConfig{CompanionCharts: []kdexv1alpha1.CompanionChart{{Name: "bad", Chart: "file:///x"}}}
			},
			reason: ConditionReasonCompanionChartRefused,
			fix:    func(h *kdexv1alpha1.HelmConfig) { h.CompanionCharts[0].Chart = "oci://r/bad" },
		},
	}
}

// newRefusedHostReconciler builds a reconciler over one host, "my-host" in
// "ns", that holds its finalizer, declares helm and records companions, with
// the default translation a full pass waits for.
func newRefusedHostReconciler(t *testing.T, mock *MockHelmClient, helm *kdexv1alpha1.HelmConfig, companions ...string) (*KDexHostReconciler, client.Client, types.NamespacedName) {
	t.Helper()
	host := helmHost("my-host")
	if len(companions) > 0 {
		host = recorded(host, companions...)
	}
	host.Finalizers = []string{hostFinalizerName}
	host.Spec.Helm = helm
	r, fc := newHelmReconciler(t, mock, nil, host)
	r.RequeueDelay = time.Second
	createDefaultTranslation(t, fc)
	return r, fc, types.NamespacedName{Namespace: "ns", Name: "my-host"}
}

// createDefaultTranslation creates the ready default translation a full
// reconcile of a host waits for.
func createDefaultTranslation(t *testing.T, fc client.Client) {
	t.Helper()
	tr := &kdexv1alpha1.KDexClusterTranslation{ObjectMeta: metav1.ObjectMeta{Name: "kdex-default-translation"}}
	kdexv1alpha1.SetConditions(&tr.Status.Conditions, kdexv1alpha1.ConditionStatuses{Ready: metav1.ConditionTrue},
		kdexv1alpha1.ConditionReasonReconcileSuccess, "ready")
	if err := fc.Create(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
}

// assertRefused checks the host shows its refusal: a failed run, Degraded
// under the refusal's own reason.
func assertRefused(t *testing.T, fc client.Client, reason kdexv1alpha1.ConditionReason) {
	t.Helper()
	got := getHost(t, fc, "my-host")
	if s := got.Status.Attributes[AttributeHelmReleaseStatus]; s != HelmStatusFailed {
		t.Errorf("helm status = %q, want %q", s, HelmStatusFailed)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(kdexv1alpha1.ConditionTypeDegraded))
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != string(reason) {
		t.Errorf("degraded condition = %+v, want True under %q", cond, reason)
	}
}

// A refusal is decided from the spec alone, so a refused host must not queue
// behind the fleet's renders to learn it, and must not come back to learn it
// again while the spec that earned it is unchanged: the next spec change wakes
// it (#70).
func TestReconcile_ARefusedHostTakesNoRenderSlotAndIsNotRequeued(t *testing.T) {
	for _, tt := range refusedHostCases() {
		t.Run(tt.name, func(t *testing.T) {
			r, fc, key := newRefusedHostReconciler(t, NewMockHelmClient(nil), tt.helm())
			// Another host's render holds the fleet's only slot.
			release, ok := r.acquireHelmRenderSlot(t.Context())
			if !ok {
				t.Fatal("could not take the render slot")
			}
			defer release()

			res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if r.helmRunInFlight(key) {
				t.Fatal("the refused host started a helm run, which waits behind the render slot")
			}
			assertRefused(t, fc, tt.reason)
			if res != (ctrl.Result{}) {
				t.Errorf("first pass result = %+v, want no requeue", res)
			}

			// Long after the last attempt, when a retry would be due.
			aged := getHost(t, fc, "my-host")
			aged.Status.Attributes[AttributeHelmReleaseLastAttempt] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			if err := fc.Status().Update(t.Context(), aged); err != nil {
				t.Fatal(err)
			}
			res, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if r.helmRunInFlight(key) {
				t.Fatal("the unchanged refused host was retried")
			}
			assertRefused(t, fc, tt.reason)
			if res != (ctrl.Result{}) {
				t.Errorf("second pass result = %+v, want no requeue", res)
			}
		})
	}
}

// The spec change that clears a refusal is what wakes the host, and it goes
// on to install.
func TestReconcile_ARefusedHostInstallsOnceItsSpecIsFixed(t *testing.T) {
	for _, tt := range refusedHostCases() {
		t.Run(tt.name, func(t *testing.T) {
			mock := NewMockHelmClient(nil)
			r, fc, key := newRefusedHostReconciler(t, mock, tt.helm())
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			awaitNoHelmRun(t, r, key)
			assertRefused(t, fc, tt.reason)

			host := getHost(t, fc, "my-host")
			tt.fix(host.Spec.Helm)
			if err := fc.Update(t.Context(), host); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			awaitNoHelmRun(t, r, key)

			if !slices.Contains(mock.Installed(), "my-host") {
				t.Errorf("installed = %v, want it to include my-host", mock.Installed())
			}
			got := getHost(t, fc, "my-host")
			if s := got.Status.Attributes[AttributeHelmReleaseStatus]; s != HelmStatusCompleted {
				t.Errorf("helm status = %q, want %q (%s)", s, HelmStatusCompleted, got.Status.Attributes[AttributeHelmReleaseError])
			}
		})
	}
}

// A refusal freezes what the host installs, never its deletion: a refused
// host -- even one whose fleet is busy rendering -- still finalizes, and the
// releases it installed before it was refused are uninstalled.
func TestReconcile_DeletingARefusedHostFinalizes(t *testing.T) {
	for _, tt := range refusedHostCases() {
		t.Run(tt.name, func(t *testing.T) {
			mock := NewMockHelmClient(map[string]map[string]string{
				"my-host": {},
				"old":     {LabelCompanionOf: "my-host"},
			})
			r, fc, key := newRefusedHostReconciler(t, mock, tt.helm(), "old")
			release, ok := r.acquireHelmRenderSlot(t.Context())
			if !ok {
				t.Fatal("could not take the render slot")
			}
			defer release()
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			assertRefused(t, fc, tt.reason)

			deleteHost(t, fc, "my-host")
			// The internal host is deleted first, and waited on, so it can
			// take a few passes; none may wait on a helm run.
			for pass := 0; pass < 5; pass++ {
				res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
				if err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				if err := fc.Get(t.Context(), key, &kdexv1alpha1.KDexHost{}); apierrors.IsNotFound(err) {
					break
				}
				if res.RequeueAfter == helmTeardownPoll {
					t.Fatal("deletion waited on a helm run the refused host should never have started")
				}
			}
			if err := fc.Get(t.Context(), key, &kdexv1alpha1.KDexHost{}); !apierrors.IsNotFound(err) {
				t.Fatalf("host still present (get = %v), want it finalized", err)
			}
			got := mock.Uninstalled()
			slices.Sort(got)
			if want := []string{"my-host", "old"}; !slices.Equal(got, want) {
				t.Errorf("uninstalled = %v, want %v", got, want)
			}
		})
	}
}

// refuseHost edits "my-host" in "ns" to a spec the operator refuses.
func refuseHost(t *testing.T, fc client.Client, tt refusedHostCase) {
	t.Helper()
	host := getHost(t, fc, "my-host")
	host.Spec.Helm = tt.helm()
	if err := fc.Update(t.Context(), host); err != nil {
		t.Fatal(err)
	}
}

// newInFlightReconciler builds a reconciler over "my-host" in "ns", which
// holds its finalizer and is not refused, whose helm runs go through mock.
func newInFlightReconciler(t *testing.T, mock utils.HelmClientInterface) (*KDexHostReconciler, client.Client, types.NamespacedName) {
	t.Helper()
	host := helmHost("my-host")
	host.Finalizers = []string{hostFinalizerName}
	r, fc := newHelmReconciler(t, mock, nil, host)
	r.RequeueDelay = time.Second
	createDefaultTranslation(t, fc)
	return r, fc, types.NamespacedName{Namespace: "ns", Name: "my-host"}
}

// A run still waiting for a render slot has done nothing yet, and the spec it
// was started for no longer stands: a refusal cancels it.
func TestReconcile_ARefusalCancelsAQueuedHelmRun(t *testing.T) {
	for _, tt := range refusedHostCases() {
		t.Run(tt.name, func(t *testing.T) {
			mock := NewMockHelmClient(nil)
			r, fc, key := newInFlightReconciler(t, mock)
			// Another host's render holds the fleet's only slot.
			release, ok := r.acquireHelmRenderSlot(t.Context())
			if !ok {
				t.Fatal("could not take the render slot")
			}
			defer release()
			ctx, cancel := context.WithCancel(t.Context())
			if !r.startHelmRun(ctx, cancel, "ns", "my-host", "hash", nil, logr.Discard()) {
				t.Fatal("startHelmRun registered nothing")
			}

			refuseHost(t, fc, tt)
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			awaitNoHelmRun(t, r, key)

			if got := mock.Installed(); len(got) != 0 {
				t.Errorf("installed = %v, want nothing: the queued run should have been cancelled", got)
			}
			assertRefused(t, fc, tt.reason)
		})
	}
}

// A run already in Helm is not cancelled by a refusal: stopping it part-way
// would leave the host's releases half upgraded. It finishes the spec it was
// started for, and its outcome does not overwrite the refusal recorded
// meanwhile, which describes the spec as it now stands.
func TestReconcile_ARefusalLetsAnInFlightHelmRunFinishAndKeepsTheRefusal(t *testing.T) {
	for _, tt := range refusedHostCases() {
		t.Run(tt.name, func(t *testing.T) {
			mock := newBlockingHelmClient("my-host", nil)
			r, fc, key := newInFlightReconciler(t, mock)
			runInBackground(t, t.Context(), r, mock, "my-host")

			refuseHost(t, fc, tt)
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			assertRefused(t, fc, tt.reason)
			refusedHash := getHost(t, fc, "my-host").Status.Attributes[AttributeHelmReleaseHash]

			close(mock.proceed)
			awaitNoHelmRun(t, r, key)

			if !slices.Contains(mock.Installed(), "my-host") {
				t.Errorf("installed = %v, want the in-flight run to have finished my-host", mock.Installed())
			}
			assertRefused(t, fc, tt.reason)
			if got := getHost(t, fc, "my-host").Status.Attributes[AttributeHelmReleaseHash]; got != refusedHash {
				t.Errorf("helm hash = %q, want the refusal's %q", got, refusedHash)
			}
		})
	}
}
