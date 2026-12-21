package webhook

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"sigs.k8s.io/yaml"
)

// webhookConfig holds the webhooks of a Mutating- or
// ValidatingWebhookConfiguration; both share the rules shape checked here.
type webhookConfig struct {
	Kind     string `json:"kind"`
	Webhooks []struct {
		Name  string                                       `json:"name"`
		Rules []admissionregistrationv1.RuleWithOperations `json:"rules"`
	} `json:"webhooks"`
}

var (
	helmActionLine = regexp.MustCompile(`(?m)^\s*\{\{-?[^\n]*\}\}\s*$\n?`)
	helmExpression = regexp.MustCompile(`\{\{.*?\}\}`)
)

// loadWebhookConfigs parses a multi-document webhook manifest. Helm template
// actions are stripped first (whole-line actions dropped, inline ones replaced
// by a placeholder) so the chart copy parses as plain YAML too.
func loadWebhookConfigs(t *testing.T, path string) []webhookConfig {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	text := helmActionLine.ReplaceAllString(string(raw), "")
	text = helmExpression.ReplaceAllString(text, "x")

	var configs []webhookConfig
	for doc := range strings.SplitSeq(text, "\n---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var cfg webhookConfig
		require.NoError(t, yaml.Unmarshal([]byte(doc), &cfg), "parse %s", path)
		configs = append(configs, cfg)
	}
	return configs
}

// TestKDexFunctionWebhooks_NotRegisteredOnStatus pins that the KDexFunction
// webhooks cover the main resource only: a status write cannot change the spec
// they act on, so registering kdexfunctions/status only adds an admission
// round-trip to every status update. Both the generated manifest and the
// hand-maintained chart copy are checked.
func TestKDexFunctionWebhooks_NotRegisteredOnStatus(t *testing.T) {
	manifests := []string{
		filepath.Join("..", "..", "config", "webhook", "manifests.yaml"),
		filepath.Join("..", "..", "chart", "templates", "webhook", "webhooks.yaml"),
	}
	want := map[string]string{
		"MutatingWebhookConfiguration":   "mutate.kdexfunction.kdex.dev",
		"ValidatingWebhookConfiguration": "validate.kdexfunction.kdex.dev",
	}

	for _, path := range manifests {
		t.Run(path, func(t *testing.T) {
			found := map[string]bool{}
			for _, cfg := range loadWebhookConfigs(t, path) {
				name, ok := want[cfg.Kind]
				if !ok {
					continue
				}
				for _, wh := range cfg.Webhooks {
					if wh.Name != name {
						continue
					}
					found[cfg.Kind] = true
					var resources []string
					for _, rule := range wh.Rules {
						resources = append(resources, rule.Resources...)
					}
					assert.Contains(t, resources, "kdexfunctions", "%s %s", cfg.Kind, name)
					assert.NotContains(t, resources, "kdexfunctions/status", "%s %s", cfg.Kind, name)
				}
			}
			for kind, name := range want {
				assert.True(t, found[kind], "%s %s not found in %s", kind, name, path)
			}
		})
	}
}
