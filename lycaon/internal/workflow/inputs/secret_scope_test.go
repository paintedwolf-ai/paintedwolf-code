package inputs

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every scope the product has can be asked for, chat is the default, and a
// secret for a whole project says what for.
func TestSecretScopes(t *testing.T) {
	normalize := func(scope, purpose string) (normalizedAskUser, error) {
		return normalizeAskUserRequest(UserInputRequest{
			Prompt:       "Deploy credential",
			ResponseType: api.FeedbackResponseSecret,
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
	for _, scope := range api.AllManagedSecretScopeValues() {
		check(string(scope), scope)
	}
	check("", api.ManagedSecretScopeChat)
	if _, err := normalize("undeclared", "publish"); err == nil {
		t.Fatal("accepted an undeclared secret scope")
	}
	if _, err := normalize(string(api.ManagedSecretScopeProject), ""); err == nil {
		t.Fatal("accepted project-wide reuse without a purpose")
	}
}
