package webhook

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// legacyAPIKeyOnly is a security block that was valid before the
// kdex-tech/fngogen#25 scheme rules and is refused by them now.
const legacyAPIKeyOnly = `[{"apiKeyHeader":["a"]}]`

// TestKDexFunctionValidator_SchemeRulesOnUpdate pins that the fngogen#25
// scheme rules are not retroactive: a function stored before them keeps
// working (status writes, finalizer removal, unrelated edits) and is only
// held to them when its spec.api.paths change.
func TestKDexFunctionValidator_SchemeRulesOnUpdate(t *testing.T) {
	validator := &KDexFunctionValidator[*kdexv1alpha1.KDexFunction]{}

	stored := func(t *testing.T) *kdexv1alpha1.KDexFunction {
		f := schemeFunction(t, legacyAPIKeyOnly)
		f.Finalizers = []string{"kdex.dev/function"}
		_, err := validator.ValidateCreate(context.Background(), f)
		require.Error(t, err, "the stored object must violate a scheme rule for these tests to mean anything")
		return f
	}

	t.Run("an update that leaves the paths unchanged passes", func(t *testing.T) {
		oldObj := stored(t)
		newObj := oldObj.DeepCopy()
		newObj.Labels = map[string]string{"team": "widgets"}

		_, err := validator.ValidateUpdate(context.Background(), oldObj, newObj)
		assert.NoError(t, err)
	})

	t.Run("paths that differ only in JSON key order are unchanged", func(t *testing.T) {
		oldObj := stored(t)
		newObj := oldObj.DeepCopy()
		item := newObj.Spec.API.Paths["/v1/widgets"]
		item.Get = &runtime.RawExtension{Raw: []byte(`{"security":[{"apiKeyHeader":["a"]}],` +
			`"responses":{"200":{"description":"Success"}},"operationId":"widgets-get",` +
			`"description":"List widgets","summary":"List widgets"}`)}
		newObj.Spec.API.Paths["/v1/widgets"] = item

		_, err := validator.ValidateUpdate(context.Background(), oldObj, newObj)
		assert.NoError(t, err)
	})

	t.Run("a finalizer removal while deleting passes", func(t *testing.T) {
		oldObj := stored(t)
		now := metav1.NewTime(time.Now())
		oldObj.DeletionTimestamp = &now
		newObj := oldObj.DeepCopy()
		newObj.Finalizers = nil

		_, err := validator.ValidateUpdate(context.Background(), oldObj, newObj)
		assert.NoError(t, err)
	})

	t.Run("a status update passes", func(t *testing.T) {
		oldObj := stored(t)
		newObj := oldObj.DeepCopy()
		newObj.Status.Detail = "Ready"
		ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				Operation:   admissionv1.Update,
				SubResource: "status",
			},
		})

		_, err := validator.ValidateUpdate(ctx, oldObj, newObj)
		assert.NoError(t, err)
	})

	t.Run("an update that changes the paths and keeps the violation is refused", func(t *testing.T) {
		oldObj := stored(t)
		newObj := schemeFunction(t, legacyAPIKeyOnly)
		newObj.Finalizers = oldObj.Finalizers
		item := newObj.Spec.API.Paths["/v1/widgets"]
		item.Summary = "Widgets, renamed"
		newObj.Spec.API.Paths["/v1/widgets"] = item

		_, err := validator.ValidateUpdate(context.Background(), oldObj, newObj)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "every security alternative requires an apiKey scheme")
	})

	t.Run("an update that introduces a violation is refused", func(t *testing.T) {
		oldObj := schemeFunction(t, `[{"bearer":["a"]}]`)
		newObj := schemeFunction(t, legacyAPIKeyOnly)

		_, err := validator.ValidateUpdate(context.Background(), oldObj, newObj)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "every security alternative requires an apiKey scheme")
	})
}
