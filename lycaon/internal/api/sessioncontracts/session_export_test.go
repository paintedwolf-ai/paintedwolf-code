package sessioncontracts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestExportSessionTranscriptFormats(t *testing.T) {
	dir := t.TempDir()
	repositories := storetest.New(t)
	srv := contractfixture.NewTestServer(t, contractfixture.WithSessionStore(repositories))
	created := contractfixture.CreateSessionAtPathOnServer(t, srv, dir, wire.SessionPostureBuild)

	patchBody := `{"title":"Ship readiness"}`
	patchReq := contractfixture.NewAuthedRequest(http.MethodPatch, "/v1/sessions/"+created.ID, strings.NewReader(patchBody))
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	srv.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	testutil.FailErr(t, "append user", srv.Admin.SessionAdmin.Transcript.TranscriptStore.AppendMessages(t.Context(), created.ID, wire.Message{
		Role:    wire.MessageRoleUser,
		Content: "please ship",
	}))
	var runID string
	err := repositories.DB().QueryRowContext(t.Context(), `SELECT id FROM workflow_runs WHERE session_id = ? ORDER BY created_at DESC LIMIT 1`, created.ID).Scan(&runID)
	testutil.FailErr(t, "read session workflow", err)
	testutil.FailErr(t, "append chrome", srv.Admin.SessionAdmin.Transcript.TranscriptStore.AppendMessages(t.Context(), created.ID, wire.Message{
		Role:           wire.MessageRoleSystem,
		Kind:           wire.MessageKindProgressUpdate,
		Content:        "should not appear in md",
		WorkflowRunID:  runID,
		ProgressUpdate: &wire.ProgressUpdateMeta{},
		Visibility:     wire.MessageVisibilityTranscript,
	}))
	testutil.FailErr(t, "append assistant", srv.Admin.SessionAdmin.Transcript.TranscriptStore.AppendMessages(t.Context(), created.ID, wire.Message{
		Role:    wire.MessageRoleAssistant,
		Content: "working on it",
	}))

	mdReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+created.ID+"/export?format=md", nil)
	mdRec := httptest.NewRecorder()
	srv.ServeHTTP(mdRec, mdReq)
	if mdRec.Code != http.StatusOK {
		t.Fatalf("md status=%d body=%s", mdRec.Code, mdRec.Body.String())
	}
	if ct := mdRec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Fatalf("md content-type=%q", ct)
	}
	cd := mdRec.Header().Get("Content-Disposition")
	short := created.ID
	if len(short) > 8 {
		short = short[:8]
	}
	wantName := `filename="Ship-readiness-` + short + `.md"`
	if !strings.Contains(cd, wantName) {
		t.Fatalf("content-disposition=%q want substring %q", cd, wantName)
	}
	body := mdRec.Body.String()
	if !strings.Contains(body, "## You") || !strings.Contains(body, "please ship") {
		t.Fatalf("md missing user turn: %s", body)
	}
	if strings.Contains(body, "should not appear in md") {
		t.Fatal("md included chrome")
	}

	jsonReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+created.ID+"/export?format=json", nil)
	jsonRec := httptest.NewRecorder()
	srv.ServeHTTP(jsonRec, jsonReq)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("json status=%d body=%s", jsonRec.Code, jsonRec.Body.String())
	}
	if ct := jsonRec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("json content-type=%q", ct)
	}
	var page wire.SessionTranscriptPage
	testutil.FailErr(t, "decode json export", json.Unmarshal(jsonRec.Body.Bytes(), &page))
	if len(page.Messages) < 3 {
		t.Fatalf("json page messages=%d", len(page.Messages))
	}
	foundChrome := false
	for _, m := range page.Messages {
		if m.Kind == wire.MessageKindProgressUpdate {
			foundChrome = true
		}
	}
	if !foundChrome {
		t.Fatal("json export must keep full-fidelity chrome rows")
	}

	badReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+created.ID+"/export?format=pdf", nil)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad format status=%d", badRec.Code)
	}
	var errBody wire.ErrorResponse
	testutil.FailErr(t, "decode error", json.Unmarshal(badRec.Body.Bytes(), &errBody))
	if errBody.Code != "export_format_invalid" {
		t.Fatalf("code=%q", errBody.Code)
	}

	missingReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/00000000-0000-0000-0000-000000000000/export", nil)
	missingRec := httptest.NewRecorder()
	srv.ServeHTTP(missingRec, missingReq)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("missing status=%d", missingRec.Code)
	}
}

// Both formats carry every message and every tool result whole, however many
// batches the transcript is read in, and a row that cannot be read is an error
// response, never a download that ends early.
func TestExportSessionTranscriptIsWholeOrAnError(t *testing.T) {
	const messages = 250
	repositories := storetest.New(t)
	srv := contractfixture.NewTestServer(t, contractfixture.WithSessionStore(repositories))
	chat := contractfixture.CreateSessionAtPathOnServer(t, srv, t.TempDir(), wire.SessionPostureBuild)
	output := strings.Repeat("a line of tool output\n", 2000) + "```\ntail of the output"
	rows := make([]wire.Message, 0, messages+2)
	for i := range messages {
		rows = append(rows, wire.Message{ID: fmt.Sprintf("message-%d", i), Role: wire.MessageRoleUser, Content: fmt.Sprintf("<message %d>", i)})
	}
	rows = append(rows,
		wire.Message{ID: "call", Role: wire.MessageRoleAssistant, ToolCalls: []wire.ToolCall{{ID: "c1", Name: "read"}}},
		wire.Message{ID: "result", Role: wire.MessageRoleTool, ToolResult: &wire.ToolResult{Tool: "read", ToolCallID: "c1", AssistantMessageID: "call", Content: output}},
	)
	testutil.FailErr(t, "append transcript", repositories.Transcript.AppendMessages(t.Context(), chat.ID, rows...))
	export := func(format string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+chat.ID+"/export?format="+format, nil))
		return w
	}

	response := export("json")
	var page wire.SessionTranscriptPage
	testutil.FailErr(t, "decode JSON export", json.Unmarshal(response.Body.Bytes(), &page))
	byID := map[string]wire.Message{}
	for i, msg := range page.Messages {
		if i > 0 && msg.Ord <= page.Messages[i-1].Ord {
			t.Fatalf("row %d is out of order", i)
		}
		byID[msg.ID] = msg
	}
	for _, row := range rows {
		if got, found := byID[row.ID]; !found || got.Content != row.Content {
			t.Fatalf("JSON export row %s = %+v", row.ID, got)
		}
	}
	if got := byID["result"].ToolResult; got == nil || got.Content != output || got.ContentRef != nil {
		t.Fatal("JSON export does not carry the whole tool result")
	}
	if page.Watermark == 0 || page.OrdBounds == nil || page.OrdBounds.LastOrd != page.Messages[len(page.Messages)-1].Ord || page.BeforeCursor != "" || page.AfterCursor != "" {
		t.Fatalf("JSON export page facts = %+v %+v", page.Watermark, page.OrdBounds)
	}

	markdown := export("md").Body.String()
	for i := range messages {
		if strings.Count(markdown, rows[i].Content+"\n") != 1 {
			t.Fatalf("Markdown export does not carry message %d once", i)
		}
	}
	if !strings.Contains(markdown, output) {
		t.Fatal("Markdown export does not carry the whole tool result")
	}

	_, err := repositories.DB().ExecContext(t.Context(), `UPDATE messages SET ts = 'unreadable' WHERE id = 'result'`)
	testutil.FailErr(t, "damage the last row", err)
	for _, format := range []string{"json", "md"} {
		if got := export(format); got.Code != http.StatusInternalServerError || got.Header().Get("Content-Disposition") != "" {
			t.Fatalf("%s export of an unreadable transcript = %d with %d bytes", format, got.Code, got.Body.Len())
		}
	}
}

// Both formats carry what a worker reported and what changed in each file. The
// file has no later read, so it cannot point to either.
func TestExportCarriesWorkerResultsAndFileChanges(t *testing.T) {
	repositories := storetest.New(t)
	srv := contractfixture.NewTestServer(t, contractfixture.WithSessionStore(repositories))
	chat := contractfixture.CreateSessionAtPathOnServer(t, srv, t.TempDir(), wire.SessionPostureBuild)
	const job = "job-1"
	_, err := repositories.DB().ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, created_at) VALUES (?, ?, ?, 'implementer', 'p', 'b', '2026-12-20T00:00:00Z')`, job, chat.ProjectID, chat.ID)
	testutil.FailErr(t, "insert worker job", err)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		Worker: "Ada", AgentType: "implementer", State: string(wire.WorkerSummaryStatusComplete),
		MergeStatus: string(wire.WorkerMergeStatusRejected), HintCode: "worker_hint",
		Summary: "Parser repaired", Body: "The <empty> input is accepted & tested.",
	})
	before, removed := "package a\n\nfunc old() {}\n", "package gone\n"
	after := "package a\n\nfunc renamed() {}\n"
	rows := []wire.Message{
		{ID: "calls", Role: wire.MessageRoleAssistant, ToolCalls: []wire.ToolCall{
			{ID: "c1", Name: "task"}, {ID: "c2", Name: "write", Args: map[string]any{"path": "a.go", "content": after}},
		}},
		{ID: "dispatched", Role: wire.MessageRoleTool, ToolResult: &wire.ToolResult{
			Tool: "task", ToolCallID: "c1", AssistantMessageID: "calls", Content: "started", Dispatch: &wire.WorkerDispatch{WorkerID: job},
		}},
		{ID: "written", Role: wire.MessageRoleTool, ToolResult: &wire.ToolResult{
			Tool: "write", ToolCallID: "c2", AssistantMessageID: "calls", Content: "ok",
			FileEdits:        []wire.FileEditSnapshot{{Path: "a.go", Before: &before, After: after}, {Path: "new.go", After: "package fresh\n"}},
			OverlayPromotion: &wire.OverlayPromotion{Files: []wire.FileEditSnapshot{{Path: "gone.go", Before: &removed, Deleted: true}}, FilesOmitted: 4000},
			FileEditsOmitted: 113,
		}},
		{ID: "reported", Role: wire.MessageRoleUser, Visibility: wire.MessageVisibilityInternal, WorkerID: job, Content: envelope, WorkerSummary: &wire.WorkerSummaryMeta{
			WorkerID: job, WorkerName: "Ada", ChildSessionID: "child", AgentType: "implementer", Status: wire.WorkerSummaryStatusComplete, Envelope: envelope,
		}},
	}
	testutil.FailErr(t, "append transcript", repositories.Transcript.AppendMessages(t.Context(), chat.ID, rows...))
	export := func(format string) string {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+chat.ID+"/export?format="+format, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s export = %d %s", format, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	var page wire.SessionTranscriptPage
	testutil.FailErr(t, "decode JSON export", json.Unmarshal([]byte(export("json")), &page))
	byID := map[string]wire.Message{}
	for _, msg := range page.Messages {
		byID[msg.ID] = msg
	}
	if got := byID["dispatched"].WorkerSummary; got == nil || got.Envelope != envelope {
		t.Errorf("JSON export worker result = %+v", got)
	}
	if calls := byID["calls"].ToolCalls; len(calls) != 2 || calls[1].Args["content"] != after {
		t.Errorf("JSON export call = %+v", calls)
	}
	written := byID["written"].ToolResult
	if written == nil || !reflect.DeepEqual(written.FileEdits, rows[2].ToolResult.FileEdits) || !reflect.DeepEqual(written.OverlayPromotion, rows[2].ToolResult.OverlayPromotion) {
		t.Errorf("JSON export file changes = %+v", written)
	}

	markdown := export("md")
	for _, line := range []string{
		"Parser repaired", "The <empty> input is accepted & tested.",
		"+++ b/a.go", "-func old() {}", "+func renamed() {}",
		"+++ b/new.go", "+package fresh", "--- a/gone.go", "-package gone", "4113",
	} {
		if strings.Count(markdown, line+"\n") != 1 {
			t.Errorf("Markdown export does not carry %q once", line)
		}
	}
	for _, fact := range []string{string(wire.WorkerMergeStatusRejected), "worker_hint"} {
		if strings.Count(markdown, fact) != 1 {
			t.Errorf("Markdown export does not carry the worker's %q once", fact)
		}
	}
	if t.Failed() {
		t.Log(markdown)
	}
}
