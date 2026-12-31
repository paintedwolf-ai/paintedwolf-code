package transcript_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestGetTranscriptPagePreservesPythonPurposeAcrossStoredReload(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	db1 := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, db1, testdbseed.DefaultProjectID, t.TempDir())
	repos1 := store.NewSQL(db1)
	svc1 := transcript.New(repos1.Sessions, repos1.Transcript, repos1.Turns, repos1.People, nil)

	sess, err := repos1.Sessions.Create(ctx, api.CreateSessionRequest{
		ProviderID: "fixture",
		Model:      "large",
		Posture:    api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	longCode := strings.Repeat("x = 1\n", 900)
	longCodeArgs := map[string]any{
		"code":    longCode,
		"purpose": "Generate quarterly PDF",
		"cwd":     "@repo",
		"args":    []any{"--strict"},
	}
	zero := 0
	longCodeCall := api.Message{
		ID:   "m-asst-long-code",
		Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{
			ID:   "call-py-long",
			Name: "python",
			Args: longCodeArgs,
		}},
	}
	longCodeResult := api.Message{
		ID:   "m-res-long-code",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			ToolCallID:         "call-py-long",
			AssistantMessageID: longCodeCall.ID,
			Tool:               "python",
			ToolArgs:           longCodeArgs,
			Content:            `{"exit_code":0}`,
			CardFacts:          []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &zero}},
		},
	}

	longPurpose := "Analyze quarterly revenue trends " + strings.Repeat("details ", 700)
	longPurposeArgs := map[string]any{
		"code":    "print(1)",
		"purpose": longPurpose,
	}
	longPurposeCall := api.Message{
		ID:   "m-asst-big-purpose",
		Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{
			ID:   "call-py-big-purpose",
			Name: "python",
			Args: longPurposeArgs,
		}},
	}
	longPurposeResult := api.Message{
		ID:   "m-res-big-purpose",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			ToolCallID:         "call-py-big-purpose",
			AssistantMessageID: longPurposeCall.ID,
			Tool:               "python",
			ToolArgs:           longPurposeArgs,
			Content:            `{"exit_code":0}`,
		},
	}

	runningLongCode := messageview.TranscriptMessage(longCodeCall)
	runningBigPurpose := messageview.TranscriptMessage(longPurposeCall)
	wantBigPurposeTitle := runningBigPurpose.ToolCalls[0].Action.Label
	if wantBigPurposeTitle == "" || wantBigPurposeTitle == "Run Python" {
		t.Fatalf("running oversized purpose title = %q, want bounded purpose", wantBigPurposeTitle)
	}

	testutil.FailErr(t, "append python messages", svc1.Append(ctx, sess.ID,
		longCodeCall, longCodeResult, longPurposeCall, longPurposeResult,
	))
	testutil.FailErr(t, "close db1", db1.Close())

	db2 := testdbfixture.OpenPath(t, dbPath)
	repos2 := store.NewSQL(db2)
	svc2 := transcript.New(repos2.Sessions, repos2.Transcript, repos2.Turns, repos2.People, nil)

	page, err := svc2.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 20})
	testutil.FailErr(t, "GetTranscriptPage after reload", err)

	byID := make(map[string]api.Message, len(page.Messages))
	for _, msg := range page.Messages {
		byID[msg.ID] = msg
	}

	reloadedLongRes, ok := byID[longCodeResult.ID]
	if !ok || reloadedLongRes.ToolResult == nil {
		t.Fatalf("reloaded page missing %s: %+v", longCodeResult.ID, page.Messages)
	}
	if reloadedLongRes.ToolResult.ToolArgsRef == nil {
		t.Fatal("reloaded long-code result missing ToolArgsRef")
	}
	if reloadedLongRes.ToolResult.Action == nil || reloadedLongRes.ToolResult.Action.Label != runningLongCode.ToolCalls[0].Action.Label {
		t.Fatalf("reloaded long-code label = %+v, want %q", reloadedLongRes.ToolResult.Action, runningLongCode.ToolCalls[0].Action.Label)
	}
	if _, hasCode := reloadedLongRes.ToolResult.ToolArgs["code"]; hasCode {
		t.Fatal("reloaded long-code preview retained oversized code")
	}
	if reloadedLongRes.ToolResult.ToolArgs["purpose"] != "Generate quarterly PDF" {
		t.Fatalf("reloaded long-code preview lost purpose: %+v", reloadedLongRes.ToolResult.ToolArgs)
	}

	reloadedBigRes, ok := byID[longPurposeResult.ID]
	if !ok || reloadedBigRes.ToolResult == nil {
		t.Fatalf("reloaded page missing %s: %+v", longPurposeResult.ID, page.Messages)
	}
	if reloadedBigRes.ToolResult.ToolArgsRef == nil {
		t.Fatal("reloaded oversized-purpose result missing ToolArgsRef")
	}
	if reloadedBigRes.ToolResult.Action == nil || reloadedBigRes.ToolResult.Action.Label != wantBigPurposeTitle {
		t.Fatalf("reloaded oversized-purpose label = %+v, want %q", reloadedBigRes.ToolResult.Action, wantBigPurposeTitle)
	}
	previewBytes, err := json.Marshal(reloadedBigRes.ToolResult.ToolArgs)
	testutil.FailErr(t, "marshal reloaded oversized-purpose preview", err)
	if len(previewBytes) > messageview.InlineArgumentsBytes {
		t.Fatalf("reloaded preview exceeded InlineArgumentsBytes: %d > %d", len(previewBytes), messageview.InlineArgumentsBytes)
	}

	storedMsgs, err := repos2.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages after reload", err)
	storedByID := make(map[string]api.Message, len(storedMsgs))
	for _, msg := range storedMsgs {
		storedByID[msg.ID] = msg
	}
	retainedCode, _, err := messageview.RetainedContent(storedByID[longCodeCall.ID], "tool_args", "call-py-long")
	testutil.FailErr(t, "RetainedContent(long code)", err)
	if !strings.Contains(retainedCode, "x = 1") {
		t.Fatalf("retained long code missing script body: len=%d", len(retainedCode))
	}
	retainedPurpose, _, err := messageview.RetainedContent(storedByID[longPurposeCall.ID], "tool_args", "call-py-big-purpose")
	testutil.FailErr(t, "RetainedContent(big purpose)", err)
	if len(retainedPurpose) <= messageview.InlineArgumentsBytes {
		t.Fatalf("retained oversized purpose was truncated: len=%d", len(retainedPurpose))
	}
}
