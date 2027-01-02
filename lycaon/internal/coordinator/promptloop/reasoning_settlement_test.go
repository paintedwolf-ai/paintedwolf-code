package promptloop

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSettlementPreservesReasoningAndPresentationBoundaries(t *testing.T) {
	const private = "Internal working note, not shown to the user.\n⟦D:model:internal_step_note⟧\nClose out."
	for _, tc := range []struct {
		name, content, visible string
		calls                  []api.ToolCall
	}{
		{"final answer", "Cleaned up.", "Cleaned up.", nil},
		{"tool step", "Inspect the container.", "", []api.ToolCall{{ID: "call-1", Name: "read", Args: map[string]any{"path": "Dockerfile"}}}},
		{"literal marker", "The closing marker is </think>.", "The closing marker is </think>.", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			directory := t.TempDir()
			db := testdbfixture.OpenPath(t, filepath.Join(directory, "store.db"))
			testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, directory)
			messages := store.NewSQL(db)
			sess, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			execution, err := messages.Turns.BeginTurn(ctx, store.TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, messages.DB(), sess.ID, string(store.TurnOriginUser))}})
			testutil.FailErr(t, "begin turn", err)
			message := api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, CreatedAt: time.Now().UTC()}
			testutil.FailErr(t, "append placeholder", messages.Transcript.AppendMessages(ctx, sess.ID, message))
			var replay string
			loop := NewPromptLoopForTest(PromptLoopDeps{Projection: ProjectionDeps{
				SettleModelOutput: messages.Turns.SettleModelOutput,
				UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
					_, err := storetest.ReplaceMessage(ctx, messages.Transcript, sessionID, messageID, msg)
					return err
				},
				Streams: &testMessageStreams{cachereplay: func(_ string, content string, _ []string) { replay = content }},
			}})
			completion := &modelcall.Completion{
				ProviderID: "fixture", Model: "fixture-model", Content: tc.content, Reasoning: private, FinishReason: "eos",
				ReasoningDetails: []json.RawMessage{json.RawMessage(`{"type":"reasoning.encrypted","data":"opaque"}`)}, ToolCalls: tc.calls,
			}
			state := &promptLoopTurnState{attemptID: execution.Attempt.ID}
			_, err = loop.Projection.settleAssistantStreamTurn(ctx, sess.ID, state, message, completion, nil, uuid.NewString(), nextModelIteration(state), false, projectroot.SessionAreas{})
			testutil.FailErr(t, "settle output", err)
			pending, err := store.NewSQL(db).Turns.ListPendingModelOutputProjectionsForSession(ctx, sess.ID)
			testutil.FailErr(t, "reload canonical output", err)
			if len(pending) != 1 || pending[0].Output.ID != state.output.id {
				t.Fatalf("canonical output identity changed: %+v", pending)
			}
			output := pending[0].Output
			var reasoning api.ModelReasoning
			testutil.FailErr(t, "decode canonical reasoning", json.Unmarshal([]byte(output.ReasoningJSON), &reasoning))
			if output.FinishReason != "eos" {
				t.Fatalf("canonical finish reason = %q", output.FinishReason)
			}
			if output.Content != tc.content || reasoning.Text != private || len(reasoning.Details) != 1 || reasoning.ProviderID != "fixture" {
				t.Fatalf("canonical channels changed: content=%q reasoning=%+v", output.Content, reasoning)
			}
			reloaded, err := store.NewSQL(db).Transcript.GetMessage(ctx, sess.ID, message.ID)
			testutil.FailErr(t, "reload transcript", err)
			if reloaded.Content != tc.content || reloaded.ModelReasoning == nil || reloaded.ModelReasoning.Text != private {
				t.Fatalf("reload lost canonical channels: %+v", reloaded)
			}
			if visible := messageview.TranscriptMessage(reloaded); visible.Content != tc.visible || replay != tc.visible {
				t.Fatalf("presentation differs: reload=%q replay=%q want=%q", visible.Content, replay, tc.visible)
			}
		})
	}
}

func TestIncompleteStreamReloadsAsWithdrawnWithObservedStop(t *testing.T) {
	ctx := t.Context()
	directory := t.TempDir()
	db := testdbfixture.OpenPath(t, filepath.Join(directory, "store.db"))
	testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, directory)
	messages := store.NewSQL(db)
	session, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	loop := NewPromptLoopForTest(PromptLoopDeps{Projection: ProjectionDeps{
		UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
			_, err := storetest.ReplaceMessage(ctx, messages.Transcript, sessionID, messageID, msg)
			return err
		},
	}})
	for _, tc := range []struct {
		cause         error
		reason, state string
	}{
		{&failure.ProviderOutputTruncatedError{FinishReason: "max_tokens"}, "max_tokens", "output_truncated"},
		{&failure.ProviderResponseInterruptedError{Cause: io.ErrUnexpectedEOF}, "", "interrupted"},
		{context.Canceled, "", "canceled"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			msg := newProvisionalAssistantMessage(api.Message{ID: uuid.NewString(), CreatedAt: time.Now().UTC()})
			testutil.FailErr(t, "append placeholder", messages.Transcript.AppendMessages(ctx, session.ID, msg))
			observed := &modelcall.Completion{
				Content: "An unfinished sentence", FinishReason: tc.reason, Reasoning: "private",
				ToolCalls: []api.ToolCall{{ID: "uncommitted", Name: "write"}},
			}
			got, err := handleStreamCollectError(ctx, loop.Model, modelcall.CompletionRequest{}, promptStreamCollection{completion: observed}, tc.cause,
				func() (*modelcall.Completion, error) { t.Fatal("retried an incomplete stream"); return nil, nil }, func() {})
			if got != observed || incompleteReplyState(err) != tc.state {
				t.Fatalf("lost partial or terminal error: %+v, %v", got, err)
			}
			testutil.FailErr(t, "withdraw partial", loop.Model.withdrawIncompleteReply(ctx, session.ID, nil, msg, got, incompleteReplyState(err)))
			reloaded, err := store.NewSQL(db).Transcript.GetMessage(ctx, session.ID, msg.ID)
			testutil.FailErr(t, "reload withdrawn response", err)
			data := "outcome: " + tc.state
			if tc.reason != "" {
				data += "\nfinish_reason: " + tc.reason
			}
			if reloaded.DraftStatus != api.DraftStatusWithdrawn || reloaded.Visibility != api.MessageVisibilityInternal ||
				reloaded.Content != observed.Content || len(reloaded.ToolCalls) != 0 || reloaded.ModelReasoning != nil ||
				len(reloaded.ContentParts) != 2 || reloaded.ContentParts[1].Content != data || reloaded.ContentParts[1].Source != "incomplete_model_output" {
				t.Fatalf("incomplete model output changed on reload: %+v", reloaded)
			}
			pending, err := messages.Turns.ListPendingModelOutputProjectionsForSession(ctx, session.ID)
			testutil.FailErr(t, "list recoverable actions", err)
			if len(pending) > 0 {
				t.Fatal("failed response created a repairable model output")
			}
		})
	}
}
