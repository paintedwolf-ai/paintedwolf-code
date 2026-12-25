package blueprints_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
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
	runs := persistence.New(contended.DB())
	runs.Transactions.SetSessionPersistence(contended.Sessions, contended.Transcript)
	testutil.FailErr(t, "bind run", persistence.New(database).State.CreateState(ctx, &api.WorkflowRun{
		SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, WorkflowID: "plan", WorkflowVersion: "1.0.1",
		Status: api.WorkflowRunStatusRunning, CurrentPhase: "research", BlueprintPath: "plans/old.md",
	}, "", nil))
	_, err = runs.Blueprints.CommitMove(ctx, blueprint.Move{ProjectID: testdbseed.DefaultProjectID, From: "plans/old.md", To: "plans/new.md"})
	testutil.FailErr(t, "move plan", err)

	proposal, err := repos.Transcript.GetMessage(ctx, sess.ID, "proposal")
	testutil.FailErr(t, "read proposal", err)
	if proposal.Content != "second text" || proposal.Blueprint.BlueprintPath != "plans/new.md" {
		t.Fatalf("proposal = %q at %q, want the second text at the new path", proposal.Content, proposal.Blueprint.BlueprintPath)
	}
}
