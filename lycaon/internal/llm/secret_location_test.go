package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The host's own locations reach the model and the store whole, whatever their file
// is called, and a credential beside one is still removed.
func TestSecretScreensKeepHostLocations(t *testing.T) {
	matcher := modelScreenMatcher(t)
	screen := NewModelSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
	for _, path := range []string{"conf/app_secrets.yml", "api_token.go", "deploy/password", "keys/private_key.pem", ".env.credentials"} {
		cited := citationmd.Citation{Path: path, Line: 3, EndLine: 14}.Token()
		for _, location := range []string{"[read#1 " + cited + "]", "[" + cited + "]", citationmd.FileLink(path, 3, 14)} {
			for _, tc := range []struct{ text, secret string }{
				{text: location},
				{text: location + " " + modelScreenGitHubToken, secret: modelScreenGitHubToken},
				{text: "token: " + modelScreenGitHubToken + "\n" + location, secret: modelScreenGitHubToken},
			} {
				request := modelSecretRequest()
				request.Messages = []api.Message{{Role: api.MessageRoleAssistant, Content: tc.text}}
				sent, err := screen.Screen(t.Context(), ScreenDestination{ID: "provider"}, request)
				testutil.FailErr(t, "screen request", err)
				stored, _ := RedactMessageForStorage(t.Context(), matcher, api.Message{Role: api.MessageRoleAssistant, Content: tc.text})
				// What the model was shown and may send back is kept as it stands.
				if again, _ := RedactMessageForStorage(t.Context(), matcher, sent.Messages[0]); again.Content != stored.Content {
					t.Errorf("%q is kept as %q, and sent back as %q", tc.text, stored.Content, again.Content)
				}
				for name, got := range map[string]string{"sent": sent.Messages[0].Content, "stored": stored.Content} {
					if !strings.Contains(got, location) || (tc.secret != "" && strings.Contains(got, tc.secret)) {
						t.Errorf("%s: %q became %q", name, tc.text, got)
					}
				}
			}
		}
	}
}
