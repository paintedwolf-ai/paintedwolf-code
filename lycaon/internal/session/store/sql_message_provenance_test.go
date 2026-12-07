package store

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMessageProvenanceRoundTrips(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	store := NewSQL(sqlDB)
	sess, err := store.Sessions.Create(context.Background(), api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	want := api.Message{
		ID: "mixed", Role: api.MessageRoleUser, Content: "inspect\nfile",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
		ContentParts: []api.MessageContentPart{
			{Content: "inspect", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted},
			{Content: "file", Origin: api.MessageOriginAttachment, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Source: "attachment", MediaType: "text/plain"},
		},
	}
	testutil.FailErr(t, "append", store.Transcript.AppendMessages(context.Background(), sess.ID, want))
	got, err := store.Transcript.GetMessages(context.Background(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(got) != 1 || got[0].Origin != want.Origin || got[0].Authority != want.Authority ||
		got[0].TrustTier != want.TrustTier || len(got[0].ContentParts) != 2 {
		t.Fatalf("round trip = %+v", got)
	}
	part := got[0].ContentParts[1]
	if part.Origin != api.MessageOriginAttachment || part.Authority != api.ContentAuthorityNone ||
		part.TrustTier != api.ContentTrustTierUntrusted ||
		part.Source != "attachment" || part.MediaType != "text/plain" {
		t.Fatalf("part = %+v", part)
	}
}

func TestMessageOriginsBatchLookup(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	other, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create other session", err)

	testutil.FailErr(t, "append session messages", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "asst-model", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Content: "hi"},
		api.Message{ID: "asst-host", Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost, Content: ""},
	))
	testutil.FailErr(t, "append other session message", st.Transcript.AppendMessages(ctx, other.ID,
		api.Message{ID: "other-host", Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost, Content: ""},
	))

	// Empty slice returns nil, nil.
	if got, err := st.Transcript.MessageOrigins(ctx, sess.ID, nil); err != nil || got != nil {
		t.Fatalf("empty ids = (%v, %v), want (nil, nil)", got, err)
	}

	// Non-matching IDs (including another session's ID) return nil, nil.
	if got, err := st.Transcript.MessageOrigins(ctx, sess.ID, []string{"missing", "other-host"}); err != nil || got != nil {
		t.Fatalf("missing ids = (%v, %v), want (nil, nil)", got, err)
	}

	// Matching IDs return their stored origins, ignoring unknown or cross-session IDs.
	got, err := st.Transcript.MessageOrigins(ctx, sess.ID, []string{"asst-model", "asst-host", "missing", "other-host"})
	testutil.FailErr(t, "lookup origins", err)
	if len(got) != 2 || got["asst-model"] != api.MessageOriginModel || got["asst-host"] != api.MessageOriginHost {
		t.Fatalf("origins = %v, want asst-model=model, asst-host=host", got)
	}

	// Canceled context surfaces query error.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.Transcript.MessageOrigins(canceledCtx, sess.ID, []string{"asst-model"}); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestObservedRowWithOriginCrossBatchAndError(t *testing.T) {
	restore := actioncard.SetCatalogLabelForTest(func(tool string) string {
		if tool == "task" {
			return "Start worker"
		}
		return toolpresentation.Label(tool)
	})
	t.Cleanup(restore)

	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	hub := events.NewMemoryHub()
	ch, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: testdbseed.DefaultProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe events", err)
	defer unsubscribe()
	outbox := eventoutbox.New(database, hub)
	outbox.Start(ctx)
	defer outbox.Close()
	st := NewSQL(database)
	st.SetEventOutbox(outbox)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	waitOutboxEmpty(t, database)
	hub.FlushDebounced()
	_ = testutil.Receive(t, "session-created event", ch)

	// Batch 1: persist the host-origin assistant call in an earlier append.
	hostAsst := api.Message{
		ID:     "asst-host-pair",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginHost,
		ToolCalls: []api.ToolCall{{
			ID:   "task:job-cross",
			Name: "task",
			Args: map[string]any{"job_id": "job-cross", "agent_type": "implementer"},
		}},
	}
	testutil.FailErr(t, "append host assistant", st.Transcript.AppendMessages(ctx, sess.ID, hostAsst))
	waitOutboxEmpty(t, database)
	_ = testutil.Receive(t, "assistant event", ch)

	// Batch 2: append the tool result separately so observedRowWithOrigin must
	// resolve call_origin from the database via GetMessageOrigin.
	rawEnv, err := xml.MarshalIndent(workercompletionxml.Doc{
		Worker:    "fixer",
		AgentType: "implementer",
		State:     string(api.WorkerSummaryStatusComplete),
		Summary:   "Cross-batch completion summary",
	}, "", "  ")
	testutil.FailErr(t, "marshal envelope", err)
	env := strings.ReplaceAll(string(rawEnv), "&#xA;", "\n")
	toolMsg := api.Message{
		ID:      "tool-host-pair",
		Role:    api.MessageRoleTool,
		Origin:  api.MessageOriginTool,
		Content: env,
		ToolResult: &api.ToolResult{
			Tool:               "task",
			ToolCallID:         "task:job-cross",
			AssistantMessageID: hostAsst.ID,
			ToolArgs:           map[string]any{"job_id": "job-cross", "agent_type": "implementer"},
			Content:            env,
			Dispatch:           &api.WorkerDispatch{WorkerID: "job-cross", ChildSessionID: "child-cross", AgentType: "implementer"},
		},
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID:       "job-cross",
			ChildSessionID: "child-cross",
			WorkerName:     "fixer",
			AgentType:      "implementer",
			Status:         api.WorkerSummaryStatusComplete,
			Envelope:       env,
		},
	}
	testutil.FailErr(t, "append tool result", st.Transcript.AppendMessages(ctx, sess.ID, toolMsg))
	waitOutboxEmpty(t, database)
	envelope := testutil.Receive(t, "tool result event", ch)
	var event api.MessageEvent
	testutil.FailErr(t, "decode tool event", json.Unmarshal(envelope.Data, &event))
	if event.Message.ToolResult == nil || event.Message.ToolResult.Action == nil {
		t.Fatalf("emitted event missing action descriptor: %+v", event.Message)
	}
	eventAction := event.Message.ToolResult.Action
	if eventAction.Label != "Worker finished" || eventAction.RowTarget != "fixer" {
		t.Fatalf("emitted event action = (%q, %q), want (Worker finished, fixer)", eventAction.Label, eventAction.RowTarget)
	}

	// Verify a subsequent single-row page read (tool row without assistant on the
	// same page) resolves the exact same host-pair label via MessageOrigins.
	page, err := st.Transcript.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 1})
	testutil.FailErr(t, "get last page", err)
	if len(page.Messages) != 1 || page.Messages[0].ID != toolMsg.ID {
		t.Fatalf("expected tool message on tail page, got %+v", page.Messages)
	}
	origins, err := st.Transcript.MessageOrigins(ctx, sess.ID, []string{hostAsst.ID})
	testutil.FailErr(t, "batch origins", err)
	projected := messageview.TranscriptMessagesWithOrigins(page.Messages, origins)
	pageAction := projected[0].ToolResult.Action
	if pageAction == nil || pageAction.Label != eventAction.Label || pageAction.RowTarget != eventAction.RowTarget {
		t.Fatalf("page action = %+v, want parity with emitted event action = %+v", pageAction, eventAction)
	}

	// Missing owning assistant row (sql.ErrNoRows) leaves callOrigin empty without error.
	orphanTool := api.Message{
		ID:     "tool-no-owner",
		Role:   api.MessageRoleTool,
		Origin: api.MessageOriginTool,
		ToolResult: &api.ToolResult{
			Tool:               "task",
			ToolCallID:         "call-missing-owner",
			AssistantMessageID: "does-not-exist",
			ToolArgs:           map[string]any{"name": "solo"},
			Dispatch:           &api.WorkerDispatch{WorkerID: "job-solo", AgentType: "implementer"},
		},
	}
	testutil.FailErr(t, "append tool with missing owner", st.Transcript.AppendMessages(ctx, sess.ID, orphanTool))

	// Non-ErrNoRows store error (e.g. canceled context) must not be swallowed.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := observedRowWithOrigin(canceledCtx, st.core.queries, sess.ID, toolMsg, nil); err == nil {
		t.Fatal("expected observedRowWithOrigin to return non-ErrNoRows store error")
	}
}
