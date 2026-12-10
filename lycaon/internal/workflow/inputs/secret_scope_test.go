package inputs

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// The declared secret scopes are exactly the ask_user schema's scope enum.
func TestSecretScopesMatchAskUserSchema(t *testing.T) {
	path := filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "tools", "schemas", "ask_user.yaml")
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read file", err)
	var doc struct {
		Schema struct {
			Properties struct {
				Secret struct {
					Properties struct {
						Scope struct {
							Enum []string `yaml:"enum"`
						} `yaml:"scope"`
					} `yaml:"properties"`
				} `yaml:"secret"`
			} `yaml:"properties"`
		} `yaml:"schema"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		testutil.FailErr(t, "unmarshal YAML document", err)
	}
	enum := doc.Schema.Properties.Secret.Properties.Scope.Enum
	if len(enum) == 0 {
		t.Fatal("ask_user schema declares no secret scopes")
	}
	for _, scope := range enum {
		if !workflowdef.SecretScope(scope).Known() {
			t.Fatalf("schema scope %q is not a declared secret scope", scope)
		}
	}
	for _, scope := range workflowdef.SecretScopes() {
		found := false
		for _, s := range enum {
			found = found || s == string(scope)
		}
		if !found {
			t.Fatalf("declared scope %q is not in the ask_user schema", scope)
		}
	}
}
