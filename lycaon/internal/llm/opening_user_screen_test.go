package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScreenedOpeningTrackingReusesOnlyTheSameMessageVersion(t *testing.T) {
	ctx := t.Context()
	matcher := modelScreenMatcher(t)
	opening := api.Message{
		ID: "opening", Seq: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, Content: "Connect with " + modelScreenGitHubToken,
	}
	stored, changed := RedactMessageForStorage(ctx, matcher, opening)
	if !changed {
		t.Fatal("opening must be screened in the stored transcript")
	}
	const reference = "{{paintedwolf-secret:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa}}"
	var asks, commits int
	screen := NewModelSecretScreen(matcher, func(_ context.Context, alert secretmatch.Alert) (secretmatch.Resolution, error) {
		asks++
		if alert.ReviewValue != modelScreenGitHubToken {
			t.Fatal("the admitted opening was not presented for review")
		}
		return secretmatch.Resolution{Decision: secretmatch.TrackAndReplace}, nil
	})
	screen.SetManagedSecretAdopter(func(_ context.Context, req ManagedSecretAdoptRequest) (string, error) {
		if req.Value != modelScreenGitHubToken || req.ProjectID != "project-1" || req.SessionID != "session-1" {
			t.Fatal("adoption did not retain the admitted value and ownership")
		}
		return reference, nil
	})
	ctx = WithOpeningUserScreen(ctx, "session-1", "project-1", opening, func(_ context.Context, prior, replacement api.Message) error {
		commits++
		if prior.Seq != stored.Seq || prior.Content != stored.Content || replacement.HostSecretRedaction.References() != 1 ||
			!strings.Contains(replacement.Content, reference) || strings.Contains(replacement.Content, modelScreenGitHubToken) {
			t.Fatal("the publication did not carry the matching version and only the managed reference")
		}
		return nil
	})
	req := modelcall.CompletionRequest{
		Messages: []api.Message{stored},
		Debug:    modelcall.RequestDebug{SessionID: "session-1", RootSessionID: "session-1", ProjectID: "project-1"},
	}
	destination := ScreenDestination{ID: "provider"}
	first, err := screen.Screen(ctx, destination, req)
	testutil.FailErr(t, "track opening", err)
	retry, err := screen.Screen(ctx, destination, req)
	testutil.FailErr(t, "retry while the matching stored version remains visible", err)
	if asks != 1 || commits != 1 || !strings.Contains(first.Messages[0].Content, reference) ||
		retry.Messages[0].Content != first.Messages[0].Content || req.Messages[0].Content != stored.Content {
		t.Fatal("retry did not reuse the previously published reference without changing its source")
	}

	newer := stored
	newer.Seq++
	req.Messages = []api.Message{newer}
	out, err := screen.Screen(ctx, destination, req)
	testutil.FailErr(t, "screen a newer opening version", err)
	if asks != 1 || commits != 1 || out.Messages[0].Content != newer.Content {
		t.Fatal("the original approval crossed into a different stored message version")
	}
}
