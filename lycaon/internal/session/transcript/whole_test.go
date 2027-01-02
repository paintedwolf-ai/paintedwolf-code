package transcript

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A transcript read from end to end is one moment of the chat: rows removed and
// appended while it is read change nothing in it, and no batch grows with it. A
// worker's call carries the summary of that moment, however far below it stands.
func TestReadWholeTranscriptIsOneMomentInBoundedBatches(t *testing.T) {
	ctx := t.Context()
	repositories := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	svc := New(repositories.Sessions, repositories.Transcript, repositories.Turns, repositories.People, nil)
	rows := make([]api.Message, 0, 2*wholeTranscriptBatch+1)
	for i := range cap(rows) {
		rows = append(rows, api.Message{ID: fmt.Sprintf("m%d", i), Role: api.MessageRoleUser, Content: "original"})
	}
	const job = "job-1"
	_, err = repositories.DB().ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, created_at) VALUES (?, ?, ?, 'implementer', 'p', 'b', '2026-12-20T00:00:00Z')`, job, testdbseed.DefaultProjectID, sess.ID)
	testutil.FailErr(t, "insert worker job", err)
	summary := func(id string, status api.WorkerSummaryStatus) api.Message {
		return api.Message{ID: id, Role: api.MessageRoleUser, WorkerID: job, WorkerSummary: &api.WorkerSummaryMeta{WorkerID: job, AgentType: "implementer", Status: status}}
	}
	// The call comes in a batch read after the change, its summary in the last one.
	rows[wholeTranscriptBatch] = api.Message{ID: rows[wholeTranscriptBatch].ID, Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: job}}}
	last := len(rows) - 1
	rows[last] = summary(rows[last].ID, api.WorkerSummaryStatusHeld)
	testutil.FailErr(t, "append transcript", repositories.Transcript.AppendMessages(ctx, sess.ID, rows...))
	stored, err := repositories.Transcript.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 1})
	testutil.FailErr(t, "read watermark", err)

	seen, batches := 0, 0
	err = svc.ReadWholeTranscript(ctx, sess.ID, func(page api.SessionTranscriptPage) error {
		if batches == 0 {
			_, err := repositories.DB().ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND ord > ?`, sess.ID, wholeTranscriptBatch/2)
			testutil.FailErr(t, "rewind while reading", err)
			testutil.FailErr(t, "append while reading", repositories.Transcript.AppendMessages(ctx, sess.ID, summary("later", api.WorkerSummaryStatusComplete)))
		}
		batches++
		if len(page.Messages) > wholeTranscriptBatch {
			t.Fatalf("batch holds %d rows, limit %d", len(page.Messages), wholeTranscriptBatch)
		}
		if page.Watermark != stored.Watermark {
			t.Fatalf("batch %d watermark = %d, want %d", batches, page.Watermark, stored.Watermark)
		}
		for _, msg := range page.Messages {
			if seen >= len(rows) || msg.ID != rows[seen].ID {
				t.Fatalf("row %d = %s", seen, msg.ID)
			}
			if msg.ToolResult != nil && (msg.WorkerSummary == nil || msg.WorkerSummary.Status != api.WorkerSummaryStatusHeld) {
				t.Fatalf("worker's call shows %+v, want the summary of the moment", msg.WorkerSummary)
			}
			seen++
		}
		return nil
	})
	testutil.FailErr(t, "read whole transcript", err)
	if seen != len(rows) || batches != 3 {
		t.Fatalf("read %d rows in %d batches, want %d in 3", seen, batches, len(rows))
	}
}

// A page leaves an oversized body to a later read; a whole transcript has no
// later read, so it carries the body itself.
func TestReadWholeTranscriptCarriesOversizedBodies(t *testing.T) {
	ctx := t.Context()
	repositories := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	svc := New(repositories.Sessions, repositories.Transcript, repositories.Turns, repositories.People, nil)
	body := strings.Repeat("output line\n", messageview.InlineContentBytes)
	args := map[string]any{"path": strings.Repeat("a", 2*messageview.InlineArgumentsBytes)}
	testutil.FailErr(t, "append transcript", repositories.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "call", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "read", Args: args}}},
		api.Message{ID: "result", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "c1", AssistantMessageID: "call", ToolArgs: args, Content: body}},
	))
	page, err := svc.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{})
	testutil.FailErr(t, "read page", err)
	if got := page.Messages[1].ToolResult; got.ContentRef == nil || got.Content != "" {
		t.Fatalf("page result = %d bytes, reference %v", len(got.Content), got.ContentRef)
	}
	visited := 0
	err = svc.ReadWholeTranscript(ctx, sess.ID, func(page api.SessionTranscriptPage) error {
		visited += len(page.Messages)
		call, result := page.Messages[0].ToolCalls[0], page.Messages[1].ToolResult
		if call.ArgsRef != nil || call.Args["path"] != args["path"] || result.ToolArgsRef != nil || result.ToolArgs["path"] != args["path"] {
			t.Fatal("whole transcript references tool arguments")
		}
		if result.ContentRef != nil || result.Content != body {
			t.Fatalf("whole result = %d bytes, want %d", len(result.Content), len(body))
		}
		return nil
	})
	testutil.FailErr(t, "read whole transcript", err)
	if visited != 2 {
		t.Fatalf("visited %d oversized rows, want 2", visited)
	}
}
