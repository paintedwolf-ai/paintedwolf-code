package inputs

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSecretVarSessions struct {
	Sessions
}

func (stubSecretVarSessions) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, ProjectID: "proj-1"}, nil
}

func TestNormalizeAskUserSecretVariableValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		variable   string
		wantHolder bool
	}{
		{name: "invalid_syntax", variable: "bad-name", wantHolder: false},
		{name: "reserved_base_env", variable: "PATH", wantHolder: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := normalizeAskUserRequest(UserInputRequest{
				Prompt:       "Provide credential",
				ResponseType: workflowdef.FeedbackResponseSecret,
				Secret:       &workflowdef.SecretInputSpec{Name: "API Key", Variable: tc.variable},
			})
			var reject *AskUserReject
			if !errors.As(err, &reject) || reject.Code != policycode.SecretVariableInvalid {
				t.Fatalf("err = %v, want SECRET_VARIABLE_INVALID", err)
			}
			if reject.Data["field"] != "secret.variable" {
				t.Fatalf("field = %v, want secret.variable", reject.Data["field"])
			}
			_, hasHolder := reject.Data["secret_variable_holder"]
			if hasHolder != tc.wantHolder {
				t.Fatalf("hasHolder = %v, want %v (data=%+v)", hasHolder, tc.wantHolder, reject.Data)
			}
		})
	}
}

func TestAskUserRequestSecretVariableCheck(t *testing.T) {
	t.Parallel()

	req := UserInputRequest{
		Prompt:       "Provide API key",
		ResponseType: workflowdef.FeedbackResponseSecret,
		Secret:       &workflowdef.SecretInputSpec{Name: "API Key", Variable: "MY_API_KEY"},
	}

	t.Run("collision_returns_secret_variable_invalid", func(t *testing.T) {
		t.Parallel()
		asks := &Asks{
			SessionStore: stubSecretVarSessions{},
			SecretVariableCheck: func(context.Context, string, string, string, string) (string, string, bool, error) {
				return "already bound", "Existing Key", false, nil
			},
		}
		_, err := asks.RequestUserInput(t.Context(), "ask-var-chat", req)
		var reject *AskUserReject
		if !errors.As(err, &reject) || reject.Code != policycode.SecretVariableInvalid {
			t.Fatalf("err = %v, want SECRET_VARIABLE_INVALID", err)
		}
		if reject.Data["secret_variable_holder"] != "Existing Key" {
			t.Fatalf("holder = %v, want Existing Key", reject.Data["secret_variable_holder"])
		}
	})

	t.Run("checker_error_propagates", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("db unavailable")
		asks := &Asks{
			SessionStore: stubSecretVarSessions{},
			SecretVariableCheck: func(context.Context, string, string, string, string) (string, string, bool, error) {
				return "", "", false, boom
			},
		}
		_, err := asks.RequestUserInput(t.Context(), "ask-var-chat", req)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
	})
}
