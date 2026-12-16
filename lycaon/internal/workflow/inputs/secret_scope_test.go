package inputs

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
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
	values := api.AllManagedSecretScopeValues()
	if len(enum) != len(values) {
		t.Fatalf("schema scopes %v differ from managed scopes %v", enum, values)
	}
	normalize := func(scope, purpose string) (normalizedAskUser, error) {
		return normalizeAskUserRequest(UserInputRequest{
			Prompt:       "Deploy credential",
			ResponseType: workflowdef.FeedbackResponseSecret,
			Secret:       &workflowdef.SecretInputSpec{Name: "deploy", Scope: scope, Purpose: purpose},
		})
	}
	check := func(scope string, want api.ManagedSecretScope) {
		t.Helper()
		ask, err := normalize(scope, "publish")
		testutil.FailErr(t, "normalize secret request", err)
		if meta := runstate.SecretInputMeta(ask.secret); meta == nil || meta.Scope != want {
			t.Fatalf("scope %q projected %+v, want %q", scope, meta, want)
		}
	}
	for i, scope := range enum {
		check(scope, values[i])
	}
	check("", api.ManagedSecretScopeChat)
	if _, err := normalize("undeclared", "publish"); err == nil {
		t.Fatal("accepted an undeclared secret scope")
	}
	if _, err := normalize(string(api.ManagedSecretScopeProject), ""); err == nil {
		t.Fatal("accepted project-wide reuse without a purpose")
	}
}
