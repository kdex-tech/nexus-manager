package webhook

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
)

// schemeFunction builds a KDexFunction with one GET operation on /v1/widgets
// whose security block is the given raw JSON ("" leaves security out).
func schemeFunction(t *testing.T, security string) *kdexv1alpha1.KDexFunction {
	t.Helper()
	op := map[string]any{
		"summary":     "List widgets",
		"operationId": "widgets-get",
		"description": "List widgets",
		"responses": map[string]any{
			"200": map[string]any{"description": "Success"},
		},
	}
	if security != "" {
		var sec any
		require.NoError(t, json.Unmarshal([]byte(security), &sec))
		op["security"] = sec
	}
	raw, err := json.Marshal(op)
	require.NoError(t, err)
	return &kdexv1alpha1.KDexFunction{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets", Namespace: "default"},
		Spec: kdexv1alpha1.KDexFunctionSpec{
			HostRef: corev1.LocalObjectReference{Name: "test-host"},
			API: kdexv1alpha1.API{
				BasePath: "/v1/widgets",
				Paths: map[string]kdexv1alpha1.PathItem{
					"/v1/widgets": {Get: &runtime.RawExtension{Raw: raw}},
				},
			},
		},
	}
}

// TestKDexFunctionValidator_SecuritySchemeRules covers the fngogen#25
// security-scheme admission rules: the function only ever receives FATs, so
// oidc is refused, and an apiKey scheme is a proxy marker that can never
// satisfy an alternative on its own or ANDed with bearer/oauth2.
func TestKDexFunctionValidator_SecuritySchemeRules(t *testing.T) {
	validator := &KDexFunctionValidator[*kdexv1alpha1.KDexFunction]{}
	ctx := context.Background()

	rejected := []struct {
		name     string
		security string
		contains []string
		equals   string
	}{
		{
			name:     "oidc is refused",
			security: `[{"bearer":["a"]},{"oidc":["a"]}]`,
			contains: []string{"spec.api.paths[/v1/widgets].get", "security[1]", `"oidc"`, "not supported"},
		},
		{
			name:     "openIdConnect alias is refused",
			security: `[{"openIdConnect":[]}]`,
			contains: []string{"spec.api.paths[/v1/widgets].get", "security[0]", `"openIdConnect"`, "not supported"},
		},
		{
			name:     "oidc inside an optional-auth op is refused",
			security: `[{},{"oidc":[]}]`,
			contains: []string{"security[1]", `"oidc"`},
		},
		{
			name:     "apiKey-only operation is refused",
			security: `[{"apiKeyHeader":["a"]},{"apiKeyQuery":["a"]}]`,
			contains: []string{"spec.api.paths[/v1/widgets].get", "every security alternative", "apiKey", "bearer or oauth2"},
		},
		{
			name:     "single apiKeyCookie alternative is refused",
			security: `[{"apiKeyCookie":[]}]`,
			contains: []string{"spec.api.paths[/v1/widgets].get", "every security alternative"},
		},
		{
			name:     "apiKey mixed with bearer in one alternative is refused",
			security: `[{"apiKeyHeader":[],"bearer":["x"]}]`,
			contains: []string{"spec.api.paths[/v1/widgets].get", "security[0]", "apiKeyHeader", "bearer", "separate alternatives"},
		},
		{
			name:     "apiKey mixed with oauth2 beside a valid alternative is refused",
			security: `[{"bearer":["x"]},{"oauth2":["x"],"apiKeyQuery":["x"]}]`,
			contains: []string{"security[1]", "apiKeyQuery", "oauth2", "separate alternatives"},
		},
		{
			name:     "an unknown scheme name is refused",
			security: `[{"bearer":["x"]},{"Bearer":["x"]}]`,
			equals: `spec.api.paths[/v1/widgets].get security[1]: scheme "Bearer" is not supported; ` +
				`use bearer, oauth2, apiKeyCookie, apiKeyHeader or apiKeyQuery`,
		},
		{
			name:     "a typo'd scopeless apiKey marker is refused",
			security: `[{"bearer":[]},{"apikeyHeader":[]}]`,
			equals: `spec.api.paths[/v1/widgets].get security[1]: scheme "apikeyHeader" is not supported; ` +
				`use bearer, oauth2, apiKeyCookie, apiKeyHeader or apiKeyQuery`,
		},
		{
			name:     "an unknown name beside bearer in one alternative is refused",
			security: `[{"bearer":["x"],"jwt":["x"]}]`,
			equals: `spec.api.paths[/v1/widgets].get security[0]: scheme "jwt" is not supported; ` +
				`use bearer, oauth2, apiKeyCookie, apiKeyHeader or apiKeyQuery`,
		},
		{
			name:     "an unknown name in an optional-auth op is refused",
			security: `[{},{"session":[]}]`,
			equals: `spec.api.paths[/v1/widgets].get security[1]: scheme "session" is not supported; ` +
				`use bearer, oauth2, apiKeyCookie, apiKeyHeader or apiKeyQuery`,
		},
		{
			name:     "security that is not an array is refused",
			security: `{"bearer":["x"]}`,
			equals:   `spec.api.paths[/v1/widgets].get security: want an array of requirement objects, got map[string]interface {}`,
		},
		{
			name:     "security that is a string is refused",
			security: `"bearer"`,
			equals:   `spec.api.paths[/v1/widgets].get security: want an array of requirement objects, got string`,
		},
		{
			name:     "a null alternative is refused",
			security: `[{"bearer":["x"]},null]`,
			equals:   `spec.api.paths[/v1/widgets].get security: alternative 1: want an object, got <nil>`,
		},
		{
			name:     "a string alternative is refused",
			security: `["bearer"]`,
			equals:   `spec.api.paths[/v1/widgets].get security: alternative 0: want an object, got string`,
		},
		{
			name:     "a scheme value that is a string is refused",
			security: `[{"oauth2":"users:write"}]`,
			equals:   `spec.api.paths[/v1/widgets].get security: security scheme "oauth2": want an array of strings, got string`,
		},
		{
			name:     "a null scheme value is refused",
			security: `[{"bearer":null}]`,
			equals:   `spec.api.paths[/v1/widgets].get security: security scheme "bearer": want an array of strings, got <nil>`,
		},
		{
			name:     "a scheme value holding a number is refused",
			security: `[{"bearer":[1]}]`,
			equals:   `spec.api.paths[/v1/widgets].get security: security scheme "bearer": want an array of strings, got an element of float64`,
		},
		{
			name:     "a malformed value in an apiKey alternative is refused",
			security: `[{"bearer":["x"]},{"apiKeyHeader":"x"}]`,
			equals:   `spec.api.paths[/v1/widgets].get security: security scheme "apiKeyHeader": want an array of strings, got string`,
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validator.ValidateCreate(ctx, schemeFunction(t, tc.security))
			require.Error(t, err)
			if tc.equals != "" {
				assert.Equal(t, tc.equals, err.Error())
			}
			for _, s := range tc.contains {
				assert.Contains(t, err.Error(), s)
			}
		})
	}

	admitted := []struct {
		name     string
		security string
	}{
		{"knowdb shape: bearer beside separate apiKey alternatives", `[{"bearer":["x"]},{"apiKeyHeader":["x"]},{"apiKeyQuery":["x"]}]`},
		{"knowdb-mcp shape: oauth2 beside bearer and apiKey alternatives", `[{"bearer":["x"]},{"oauth2":["x"]},{"apiKeyHeader":["x"]}]`},
		{"oauth2 alone", `[{"oauth2":["x"]}]`},
		{"bearer with no entitlement", `[{"bearer":[]}]`},
		{"anonymous {} beside apiKey alternatives", `[{},{"apiKeyHeader":[]},{"apiKeyQuery":[]}]`},
		{"optional auth", `[{},{"bearer":["a"]}]`},
		{"security: [] (anonymous)", `[]`},
		{"no security", ``},
	}
	for _, tc := range admitted {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validator.ValidateCreate(ctx, schemeFunction(t, tc.security))
			assert.NoError(t, err)
		})
	}
}

// TestKDexFunctionValidator_KnowdbFilesSecurityFixture runs the security rules
// over the per-op security block of the live dev knowdb-files KDexFunction
// (testdata/knowdb-files-security.json, security fields only). Every op
// declares [{bearer: [...]}, {apiKeyHeader: [...]}, {apiKeyQuery: [...]}],
// the shape every service-backed knowdb function uses; it must stay valid.
func TestKDexFunctionValidator_KnowdbFilesSecurityFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/knowdb-files-security.json")
	require.NoError(t, err)

	var fixture map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.Len(t, fixture, 15)

	paths := make(map[string]kdexv1alpha1.PathItem, len(fixture))
	ops := 0
	for p, methods := range fixture {
		var item kdexv1alpha1.PathItem
		for m, op := range methods {
			ext := &runtime.RawExtension{Raw: op}
			switch m {
			case "get":
				item.Get = ext
			case "post":
				item.Post = ext
			case "patch":
				item.Patch = ext
			case "delete":
				item.Delete = ext
			default:
				t.Fatalf("unexpected method %q in fixture", m)
			}
			ops++
		}
		paths[p] = item
	}
	require.Equal(t, 19, ops)

	spec := &kdexv1alpha1.KDexFunctionSpec{
		API: kdexv1alpha1.API{BasePath: "/api/v1/files", Paths: paths},
	}
	assert.NoError(t, validateSecuritySchemes(spec))
}
