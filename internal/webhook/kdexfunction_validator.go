package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
	"kdex.dev/crds/linter"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The webhook is not registered for the kdexfunctions/status subresource (the
// chart mirrors this marker): the validator checks the spec, which a status
// write cannot change, so the registration would only add an admission
// round-trip to every status update. ValidateUpdate still lets any subresource
// write through in case one is routed here.
// +kubebuilder:webhook:path=/validate-kdex-dev-v1alpha1-kdexfunction,mutating=false,failurePolicy=Ignore,sideEffects=None,groups=kdex.dev,resources=kdexfunctions,verbs=create;update,versions=v1alpha1,name=validate.kdexfunction.kdex.dev,admissionReviewVersions=v1

type KDexFunctionValidator[T runtime.Object] struct {
}

var _ admission.Validator[*kdexv1alpha1.KDexFunction] = &KDexFunctionValidator[*kdexv1alpha1.KDexFunction]{}

func (v *KDexFunctionValidator[T]) ValidateCreate(ctx context.Context, obj T) (admission.Warnings, error) {
	return nil, v.validate(ctx, obj, true)
}

// ValidateUpdate never blocks a function that is being deleted (a finalizer
// removal must go through, or the CR hangs in Terminating) or a write to a
// subresource such as status. It applies the security-scheme rules only when
// spec.api.paths changed, so a function stored before a rule existed keeps
// working until its paths are edited (kdex-tech/fngogen#25).
func (v *KDexFunctionValidator[T]) ValidateUpdate(ctx context.Context, oldObj, newObj T) (admission.Warnings, error) {
	newFunction, ok := any(newObj).(*kdexv1alpha1.KDexFunction)
	if !ok || newFunction == nil {
		return nil, v.validate(ctx, newObj, true)
	}
	if newFunction.DeletionTimestamp != nil {
		return nil, nil
	}
	if req, err := admission.RequestFromContext(ctx); err == nil && req.SubResource != "" {
		return nil, nil
	}
	schemes := true
	if oldFunction, ok := any(oldObj).(*kdexv1alpha1.KDexFunction); ok && oldFunction != nil {
		schemes = pathsChanged(oldFunction.Spec.API.Paths, newFunction.Spec.API.Paths)
	}
	return nil, v.validate(ctx, newObj, schemes)
}

// pathsChanged compares two spec.api.paths semantically, as JSON, so a
// re-serialisation that only reorders keys is not a change. If either side
// cannot be compared it reports a change, which keeps the rules applied.
func pathsChanged(oldPaths, newPaths map[string]kdexv1alpha1.PathItem) bool {
	normalize := func(paths map[string]kdexv1alpha1.PathItem) (any, error) {
		raw, err := json.Marshal(paths)
		if err != nil {
			return nil, err
		}
		var out any
		err = json.Unmarshal(raw, &out)
		return out, err
	}
	oldNorm, err := normalize(oldPaths)
	if err != nil {
		return true
	}
	newNorm, err := normalize(newPaths)
	if err != nil {
		return true
	}
	return !reflect.DeepEqual(oldNorm, newNorm)
}

func (v *KDexFunctionValidator[T]) ValidateDelete(ctx context.Context, obj T) (admission.Warnings, error) {
	return nil, nil
}

// validate checks obj; schemes says whether to apply the security-scheme
// rules (see ValidateUpdate).
func (v *KDexFunctionValidator[T]) validate(_ context.Context, obj T, schemes bool) error {
	var function *kdexv1alpha1.KDexFunction

	switch t := any(obj).(type) {
	case *kdexv1alpha1.KDexFunction:
		function = t
	default:
		return fmt.Errorf("unsupported type: %T", t)
	}

	spec := &function.Spec

	// 1. Structural Validation
	if spec.HostRef.Name == "" {
		return fmt.Errorf("spec.hostRef.name must not be empty")
	}

	re := spec.API.BasePathRegex()
	if !re.MatchString(spec.API.BasePath) {
		return fmt.Errorf("spec.api.basePath %s does not match %s", spec.API.BasePath, re.String())
	}

	re = spec.API.ItemPathRegex()
	for curPath := range spec.API.Paths {
		if !re.MatchString(curPath) {
			return fmt.Errorf("spec.api.paths[%s] does not match %s", curPath, re.String())
		}
	}

	// 2. Security schemes, on the RAW per-op security (kdex-tech/fngogen#25).
	// This must run before validateOpenAPI, which rewrites every scheme to
	// bearer for vacuum.
	if schemes {
		if err := validateSecuritySchemes(spec); err != nil {
			return err
		}
	}

	// 3. OpenAPI Validation using vacuum
	if err := v.validateOpenAPI(spec); err != nil {
		return fmt.Errorf("OpenAPI validation failed: %w", err)
	}

	return nil
}

// apiKeySchemes are the requirement keys that mark "this function accepts API
// keys". At the gate they turn on the PASETO bridge; nothing ever fills their
// slot, so an alternative containing one can never be satisfied there, and
// the generated function drops such alternatives (kdex-tech/fngogen#25).
var apiKeySchemes = map[string]bool{
	"apiKeyCookie": true,
	"apiKeyHeader": true,
	"apiKeyQuery":  true,
}

// tokenSchemes are the requirement keys whose strings both the gate and the
// function check against the caller's entitlements.
var tokenSchemes = map[string]bool{
	"bearer": true,
	"oauth2": true,
}

// refusedSchemes are refused outright: a function only ever receives FATs,
// so an OpenID Connect requirement can never mean anything to it.
var refusedSchemes = map[string]bool{
	"oidc":          true,
	"openIdConnect": true,
}

// rawOperation is one of a path item's operation slots, by lower-case method.
type rawOperation struct {
	name string
	raw  *runtime.RawExtension
}

// rawOperations lists the nine operation slots of pathItem in a fixed order;
// a slot the spec leaves out has a nil raw.
func rawOperations(pathItem kdexv1alpha1.PathItem) []rawOperation {
	return []rawOperation{
		{"connect", pathItem.Connect},
		{"delete", pathItem.Delete},
		{"get", pathItem.Get},
		{"head", pathItem.Head},
		{"options", pathItem.Options},
		{"patch", pathItem.Patch},
		{"post", pathItem.Post},
		{"put", pathItem.Put},
		{"trace", pathItem.Trace},
	}
}

// validateSecuritySchemes walks the RAW per-operation security of every path,
// before validateOpenAPI rewrites every scheme to bearer for vacuum, and
// refuses requirements that neither the gate nor the function can honour:
//
//  1. an oidc (or openIdConnect) requirement, anywhere;
//  2. a scheme name other than bearer, oauth2 and the three apiKey markers,
//     anywhere: the gate never fills it, and a typo must not silently change
//     what the function checks;
//  3. a non-empty security array in which every alternative contains an
//     apiKey scheme (and none is {}), since nothing can ever satisfy it;
//  4. an alternative that ANDs an apiKey scheme with bearer or oauth2.
//
// It also refuses a security block of the wrong shape: not an array, an
// alternative that is not an object (null included), or a scheme value that
// is not an array of strings. Admission thus refuses everything fngogen
// refuses at generation, with the same wording after the location (fngogen
// says "security of METHOD /path", this says "spec.api.paths[/path].method").
//
// Within an alternative the value shapes are checked first, then the names in
// sorted order; rules 1, 2 and 4 are per alternative and come before rule 3,
// so an op made only of mixed alternatives gets the more specific message.
// An operation that is not a JSON object is left to vacuum.
func validateSecuritySchemes(spec *kdexv1alpha1.KDexFunctionSpec) error {
	for _, pathKey := range slices.Sorted(maps.Keys(spec.API.Paths)) {
		for _, op := range rawOperations(spec.API.Paths[pathKey]) {
			if op.raw == nil {
				continue
			}
			var parsed map[string]any
			if err := json.Unmarshal(op.raw.Raw, &parsed); err != nil {
				continue
			}
			where := fmt.Sprintf("spec.api.paths[%s].%s", pathKey, op.name)
			security, err := securityAlternatives(parsed, where+" security")
			if err != nil {
				return err
			}
			if err := checkOperationSecurity(where, security); err != nil {
				return err
			}
		}
	}
	return nil
}

// securityAlternatives returns op's security alternatives. An absent or null
// security is no alternatives; any other value that is not an array of
// objects is an error naming where.
func securityAlternatives(op map[string]any, where string) ([]map[string]any, error) {
	raw, ok := op["security"]
	if !ok || raw == nil {
		return nil, nil
	}
	sec, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: want an array of requirement objects, got %T", where, raw)
	}
	alts := make([]map[string]any, len(sec))
	for i, a := range sec {
		alt, ok := a.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: alternative %d: want an object, got %T", where, i, a)
		}
		alts[i] = alt
	}
	return alts, nil
}

// checkSchemeValues refuses a scheme value in alt that is not an array of
// strings; read leniently, {"oauth2": "users:write"} would be a requirement
// nothing checks. where names the security block.
func checkSchemeValues(where string, alt map[string]any) error {
	for _, name := range slices.Sorted(maps.Keys(alt)) {
		list, ok := alt[name].([]any)
		if !ok {
			return fmt.Errorf("%s: security scheme %q: want an array of strings, got %T", where, name, alt[name])
		}
		for _, v := range list {
			if _, ok := v.(string); !ok {
				return fmt.Errorf("%s: security scheme %q: want an array of strings, got an element of %T", where, name, v)
			}
		}
	}
	return nil
}

func checkOperationSecurity(where string, security []map[string]any) error {
	if len(security) == 0 {
		return nil
	}
	allAPIKey := true
	for i, alt := range security {
		if err := checkSchemeValues(where+" security", alt); err != nil {
			return err
		}
		var apiKey, token string
		for _, scheme := range slices.Sorted(maps.Keys(alt)) {
			switch {
			case refusedSchemes[scheme]:
				return fmt.Errorf(
					"%s security[%d]: scheme %q is not supported: a function only receives FATs; use bearer or oauth2",
					where, i, scheme)
			case apiKeySchemes[scheme]:
				if apiKey == "" {
					apiKey = scheme
				}
			case tokenSchemes[scheme]:
				if token == "" {
					token = scheme
				}
			default:
				return fmt.Errorf(
					"%s security[%d]: scheme %q is not supported; use bearer, oauth2, apiKeyCookie, apiKeyHeader or apiKeyQuery",
					where, i, scheme)
			}
		}
		if apiKey != "" && token != "" {
			return fmt.Errorf(
				"%s security[%d]: alternative mixes %s with %s, which can never be satisfied at the gate; "+
					"use separate alternatives, e.g. [{%s: [...]}, {%s: [...]}]",
				where, i, apiKey, token, token, apiKey)
		}
		if apiKey == "" {
			allAPIKey = false
		}
	}
	if allAPIKey {
		return fmt.Errorf(
			"%s: every security alternative requires an apiKey scheme, which nothing can satisfy at the gate; "+
				"add a bearer or oauth2 alternative (an apiKey scheme only marks that the function also accepts API keys)",
			where)
	}
	return nil
}

func (v *KDexFunctionValidator[T]) validateOpenAPI(spec *kdexv1alpha1.KDexFunctionSpec) error {
	// Build a minimal OpenAPI 3.0 document from the spec.API
	openAPIDoc := map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       "Function API",
			"version":     "1.0.0",
			"description": "Auto-generated OpenAPI specification for KDexFunction",
		},
		"paths": map[string]any{},
		"components": map[string]any{
			"responses": map[string]any{
				"BadRequest": map[string]any{
					"description": "Bad Request",
				},
				"Found": map[string]any{
					"description": "Found",
				},
				"InternalServerError": map[string]any{
					"description": "Internal Server Error",
				},
				"NotFound": map[string]any{
					"description": "Not Found",
				},
				"SeeOther": map[string]any{
					"description": "See Other",
				},
				"Unauthorized": map[string]any{
					"description": "Unauthorized",
				},
			},
			"securitySchemes": map[string]any{},
		},
	}

	components := openAPIDoc["components"].(map[string]any)
	securitySchemes := components["securitySchemes"].(map[string]any)

	collector := func(op map[string]any) {
		v, ok := op["security"]
		if !ok {
			return
		}
		// security is user-supplied JSON; tolerate the wrong shape instead of
		// panicking on an unchecked type assertion.
		arr, ok := v.([]any)
		if !ok {
			return
		}
		for _, itm := range arr {
			m, ok := itm.(map[string]any)
			if !ok {
				continue
			}
			for k := range m {
				securitySchemes[k] = map[string]any{
					"type":   "http",
					"scheme": "bearer",
				}
			}
		}
	}

	// Convert spec.API.Paths to standard OpenAPI paths
	paths := make(map[string]any)
	for pathKey, pathItem := range spec.API.Paths {
		pathObj := make(map[string]any)

		if pathItem.Description != "" {
			pathObj["description"] = pathItem.Description
		}
		if pathItem.Summary != "" {
			pathObj["summary"] = pathItem.Summary
		}

		// Add operations
		for _, opInfo := range rawOperations(pathItem) {
			if opInfo.raw != nil {
				var op map[string]any
				if err := json.Unmarshal(opInfo.raw.Raw, &op); err == nil {
					pathObj[opInfo.name] = op
					collector(op)
				}
			}
		}

		// Copy path-level OpenAPI parameters. Parameters declared at the
		// path-item level apply to every operation under the path, so they must
		// be carried into the synthesized doc; otherwise the validator sees
		// templated path segments with no matching parameter declaration. See
		// issue #18.
		if len(pathItem.Parameters) > 0 {
			params := make([]any, 0, len(pathItem.Parameters))
			for _, paramRaw := range pathItem.Parameters {
				var p any
				if err := json.Unmarshal(paramRaw.Raw, &p); err == nil {
					params = append(params, p)
				}
			}
			pathObj["parameters"] = params
		}

		paths[pathKey] = pathObj
	}
	openAPIDoc["paths"] = paths

	// Add schemas if present
	if len(spec.API.Schemas) > 0 {
		schemas := make(map[string]any)
		for schemaKey, schemaRaw := range spec.API.Schemas {
			var schema map[string]any
			if err := json.Unmarshal(schemaRaw.Raw, &schema); err == nil {
				schemas[schemaKey] = schema
			}
		}
		// Add schemas to existing components
		if components, ok := openAPIDoc["components"].(map[string]any); ok {
			components["schemas"] = schemas
		}
	}

	// Marshal to JSON for vacuum
	specBytes, err := json.Marshal(openAPIDoc)
	if err != nil {
		return fmt.Errorf("failed to marshal OpenAPI spec: %w", err)
	}

	// Run vacuum linter
	results, err := linter.LintSpec(specBytes)
	if err != nil {
		return fmt.Errorf("linting error: %w", err)
	}

	// Check for errors in results
	var errorMessages []string
	for _, result := range results {
		// Only fail on errors, not warnings
		if result.Rule.Severity == "error" {
			errorMessages = append(errorMessages, fmt.Sprintf("%s: %s", result.Rule.Name, result.Message))
		}
	}

	if len(errorMessages) > 0 {
		return fmt.Errorf("OpenAPI spec validation errors: %s", strings.Join(errorMessages, "; "))
	}

	return nil
}
