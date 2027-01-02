package transcript

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func redactPassed(_ context.Context, msg api.Message) (api.Message, bool) {
	changed := msg.Content == "passed"
	if changed {
		msg.Content = "[REDACTED]"
	}
	return msg, changed
}

// Another transaction changes the row just before each operation writes it.
func TestTranscriptChangesKeepWhatWasStoredMeanwhile(t *testing.T) {
	ctx := t.Context()
	pass := api.Message{ID: "row", Role: api.MessageRoleTool, Content: "passed", ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call", Content: "passed"}}
	for name, tc := range map[string]struct {
		row   api.Message
		write func(*Service, string, api.Message) error
		want  func(api.Message) bool
	}{
		"patch": {row: pass,
			write: func(svc *Service, sessionID string, _ api.Message) error {
				return svc.Update(ctx, sessionID, "row", api.Message{Content: "settled"})
			},
			want: func(msg api.Message) bool { return msg.Content == "settled" }},
		"program effects": {row: pass,
			write: func(svc *Service, sessionID string, _ api.Message) error {
				return svc.applyProgramEffects(ctx, sessionID, "row", tools.ProgramEffects{FileEdits: []api.FileEditSnapshot{textEdit("b.go", "1", "2")}})
			},
			want: func(msg api.Message) bool { return len(msg.ToolResult.FileEdits) == 1 }},
		"withdrawn draft": {row: api.Message{ID: "row", Role: api.MessageRoleAssistant, Content: "draft", Visibility: api.MessageVisibilityInternal, DraftStatus: api.DraftStatusLive},
			write: func(svc *Service, sessionID string, _ api.Message) error {
				return svc.WithdrawUnsettledDrafts(ctx, sessionID)
			},
			want: func(msg api.Message) bool { return msg.DraftStatus == api.DraftStatusWithdrawn }},
		"screening": {row: pass,
			write: func(svc *Service, sessionID string, read api.Message) error {
				svc.SetRedactor(redactPassed)
				_, err := secretSweep{service: svc, root: sessionID, generation: 1}.rescreenStoredMessage(ctx, sessionID, read)
				return err
			},
			want: func(msg api.Message) bool { return msg.Content == "[REDACTED]" }},
	} {
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "sessions.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			repos := store.NewSQL(database)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "append row", repos.Transcript.AppendMessages(ctx, sess.ID, tc.row))
			read, err := repos.Transcript.GetMessage(ctx, sess.ID, "row")
			testutil.FailErr(t, "read row", err)

			contended := store.NewSQL(testdbfixture.BeforeWrite(database, func() {
				_, _, err := repos.Transcript.ChangeMessage(ctx, sess.ID, "row", func(msg *api.Message) (bool, error) {
					msg.EvidenceHandles = []string{"meanwhile"}
					return true, nil
				})
				testutil.FailErr(t, "change row meanwhile", err)
			}))
			svc := New(contended.Sessions, contended.Transcript, contended.Turns, contended.People, nil)
			testutil.FailErr(t, "change row", tc.write(svc, sess.ID, read))

			got, err := repos.Transcript.GetMessage(ctx, sess.ID, "row")
			testutil.FailErr(t, "read changed row", err)
			if len(got.EvidenceHandles) != 1 || !tc.want(got) {
				t.Fatalf("changed row = %+v, want both changes", got)
			}
		})
	}
}
