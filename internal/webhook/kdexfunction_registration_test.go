package webhook

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

// functionWebhooks names the KDexFunction webhook expected in each
// configuration kind.
var functionWebhooks = map[string]string{
	"MutatingWebhookConfiguration":   "mutate.kdexfunction.kdex.dev",
	"ValidatingWebhookConfiguration": "validate.kdexfunction.kdex.dev",
}

// parseWebhookConfigs parses a multi-document webhook manifest.
func parseWebhookConfigs(text string) ([]webhookConfig, error) {
	var configs []webhookConfig
	for doc := range strings.SplitSeq(text, "\n---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var cfg webhookConfig
		if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
			return nil, err
		}
		configs = append(configs, cfg)
	}
	return configs, nil
}

// renderChartWebhooks renders the chart's webhook template with helm, so
// conditionals in the chart are evaluated rather than flattened.
func renderChartWebhooks(t *testing.T) string {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not on PATH: skipping the chart half of the KDexFunction webhook registration check")
	}
	out, err := exec.Command(helm, "template", "kdex-nexus-manager", filepath.Join("..", "..", "chart"),
		"--set", "webhook.enable=true",
		"--show-only", "templates/webhook/webhooks.yaml").CombinedOutput()
	require.NoError(t, err, "helm template: %s", out)
	return string(out)
}

// assertFunctionWebhooksNotOnStatus checks that both KDexFunction webhooks are
// present in configs and registered on kdexfunctions but not on
// kdexfunctions/status.
func assertFunctionWebhooksNotOnStatus(t assert.TestingT, configs []webhookConfig, source string) {
	found := map[string]bool{}
	for _, cfg := range configs {
		name, ok := functionWebhooks[cfg.Kind]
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
	for kind, name := range functionWebhooks {
		assert.True(t, found[kind], "%s %s not found in %s", kind, name, source)
	}
}

// TestKDexFunctionWebhooks_NotRegisteredOnStatus pins that the KDexFunction
// webhooks cover the main resource only: a status write cannot change the spec
// they act on, so registering kdexfunctions/status only adds an admission
// round-trip to every status update. Both the generated manifest and the
// rendered chart are checked.
func TestKDexFunctionWebhooks_NotRegisteredOnStatus(t *testing.T) {
	t.Run("manifest", func(t *testing.T) {
		path := filepath.Join("..", "..", "config", "webhook", "manifests.yaml")
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		configs, err := parseWebhookConfigs(string(raw))
		require.NoError(t, err, "parse %s", path)
		assertFunctionWebhooksNotOnStatus(t, configs, path)
	})

	t.Run("chart", func(t *testing.T) {
		configs, err := parseWebhookConfigs(renderChartWebhooks(t))
		require.NoError(t, err, "parse rendered chart")
		assertFunctionWebhooksNotOnStatus(t, configs, "rendered chart")
	})

	// The check must flag a status registration in rendered output; a crafted
	// document stands in for a chart that has one.
	t.Run("flags a status registration", func(t *testing.T) {
		crafted := `---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
webhooks:
  - name: mutate.kdexfunction.kdex.dev
    rules:
      - apiGroups:
          - kdex.dev
        resources:
          - kdexfunctions
          - kdexfunctions/status
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
webhooks:
  - name: validate.kdexfunction.kdex.dev
    rules:
      - apiGroups:
          - kdex.dev
        resources:
          - kdexfunctions
`
		configs, err := parseWebhookConfigs(crafted)
		require.NoError(t, err)
		rec := &recordingT{}
		assertFunctionWebhooksNotOnStatus(rec, configs, "crafted")
		require.Len(t, rec.errors, 1)
		assert.Contains(t, rec.errors[0], "kdexfunctions/status")
		assert.Contains(t, rec.errors[0], "mutate.kdexfunction.kdex.dev")
	})
}

// recordingT collects assertion failures instead of failing the test.
type recordingT struct{ errors []string }

func (r *recordingT) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
