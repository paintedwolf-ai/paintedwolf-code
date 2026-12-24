package blueprints

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMovedPlanKeepsTheProposalTextStoredMeanwhile(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := store.NewSQL(database)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append proposal", repos.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "proposal", Role: api.MessageRoleAssistant, Kind: api.MessageKindBlueprint, Content: "first text",
		Blueprint: &api.BlueprintMeta{BlueprintPath: "plans/old.md"},
	}))
	contended := store.NewSQL(testdbfixture.BeforeWrite(database, func() {
		_, _, err := repos.Transcript.ChangeMessage(ctx, sess.ID, "proposal", func(msg *api.Message) (bool, error) {
			msg.Content = "second text"
			return true, nil
		})
		testutil.FailErr(t, "store second text", err)
	}))
	service := &Service{TranscriptStore: contended.Transcript,
		Transcript: &publication.Messages{SessionStore: contended.Sessions, TranscriptStore: contended.Transcript}}
	testutil.FailErr(t, "move plan", service.retargetBlueprintTranscriptPath(ctx, sess.ID, "plans/old.md", "plans/new.md"))

	proposal, err := repos.Transcript.GetMessage(ctx, sess.ID, "proposal")
	testutil.FailErr(t, "read proposal", err)
	if proposal.Content != "second text" || proposal.Blueprint.BlueprintPath != "plans/new.md" {
		t.Fatalf("proposal = %q at %q, want the second text at the new path", proposal.Content, proposal.Blueprint.BlueprintPath)
	}
}
