package transcript

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func openScreenedTranscript(t *testing.T) (*Service, string) {
	t.Helper()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil), sess.ID
}

func TestApplyTrackedUserMessagePreservesNewerOpening(t *testing.T) {
	ctx := t.Context()
	svc, sessionID := openScreenedTranscript(t)
	rows := []api.Message{{
		ID: "opening", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "screened opening",
	}}
	testutil.FailErr(t, "write opening message", svc.Append(ctx, sessionID, rows...))
	before := rows[0]
	tracked := before
	tracked.Content = "opening with managed reference"
	tracked.HostSecretRedaction = api.NewHostSecretRedactionMeta([]api.RedactedSpan{{
		Field: "content", Start: len("opening with "), Length: len("managed reference"), Kind: api.RedactionKindManagedReference,
	}})
	testutil.FailErr(t, "publish tracked opening", svc.ApplyTrackedUserMessage(ctx, sessionID, before, tracked))
	current, err := svc.transcriptStore.GetMessage(ctx, sessionID, before.ID)
	testutil.FailErr(t, "read tracked opening", err)
	if current.Content != tracked.Content || current.Seq <= before.Seq || current.HostSecretRedaction.References() != 1 {
		t.Fatal("the tracked opening did not persist its new sequence and managed reference")
	}

	tracked.Content = "stale replacement"
	testutil.FailErr(t, "ignore stale opening", svc.ApplyTrackedUserMessage(ctx, sessionID, before, tracked))
	after, err := svc.transcriptStore.GetMessage(ctx, sessionID, before.ID)
	testutil.FailErr(t, "read newer opening", err)
	if after.Seq != current.Seq || after.Content != current.Content || after.HostSecretRedaction.References() != 1 {
		t.Fatal("the stale result changed the currently projected opening")
	}

	missing := before
	missing.ID = "removed-opening"
	testutil.FailErr(t, "ignore missing opening", svc.ApplyTrackedUserMessage(ctx, sessionID, missing, tracked))
}

func TestScreenSessionTextUsesOwningSessionAttribution(t *testing.T) {
	svc, sessionID := openScreenedTranscript(t)
	ctx := t.Context()
	const input = "workflow request"
	if got := svc.ScreenSessionText(ctx, sessionID, input); got != input {
		t.Fatalf("unconfigured screen changed text to %q", got)
	}
	svc.SetRedactor(func(ctx context.Context, msg api.Message) (api.Message, bool) {
		attr := secretmatch.AskAttributionFrom(ctx)
		if attr.ProjectID != testdbseed.DefaultProjectID || attr.SessionID != sessionID || msg.Content != input {
			t.Fatal("screen did not receive the request's owning project and session")
		}
		msg.Content = "screened request"
		return msg, true
	})
	if got := svc.ScreenSessionText(ctx, sessionID, input); got != "screened request" {
		t.Fatalf("screen result = %q", got)
	}
}
