package promptloop

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/mcp"
	storepkg "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/pkg/api"
)

const storageBoundarySecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"

func testStorageRedactor(_ context.Context, msg api.Message) (api.Message, bool) {
	out := msg
	out.Content = strings.ReplaceAll(msg.Content, storageBoundarySecret, "[REDACTED]")
	if len(msg.ContentParts) > 0 {
		out.ContentParts = append([]api.MessageContentPart(nil), msg.ContentParts...)
		for i := range out.ContentParts {
			out.ContentParts[i].Content = strings.ReplaceAll(out.ContentParts[i].Content, storageBoundarySecret, "[REDACTED]")
		}
	}
	if msg.ToolResult != nil {
		clone := *msg.ToolResult
		clone.Content = strings.ReplaceAll(msg.ToolResult.Content, storageBoundarySecret, "[REDACTED]")
		clone.ToolArgs = make(map[string]any, len(msg.ToolResult.ToolArgs))
		for key, value := range msg.ToolResult.ToolArgs {
			if text, ok := value.(string); ok {
				value = strings.ReplaceAll(text, storageBoundarySecret, "[REDACTED]")
			}
			clone.ToolArgs[key] = value
		}
		out.ToolResult = &clone
	}
	if len(msg.ToolCalls) > 0 {
		out.ToolCalls = append([]api.ToolCall(nil), msg.ToolCalls...)
		for i := range out.ToolCalls {
			out.ToolCalls[i].Args = redactTestStorageMap(out.ToolCalls[i].Args)
			out.ToolCalls[i].ExtraContent = redactTestStorageMap(out.ToolCalls[i].ExtraContent)
		}
	}
	changed := out.Content != msg.Content ||
		(len(msg.ContentParts) > 0 && out.ContentParts[0].Content != msg.ContentParts[0].Content) ||
		(out.ToolResult != nil && msg.ToolResult != nil &&
			(out.ToolResult.Content != msg.ToolResult.Content ||
				out.ToolResult.ToolArgs["token"] != msg.ToolResult.ToolArgs["token"])) ||
		(len(msg.ToolCalls) > 0 && out.ToolCalls[0].Args["content"] != msg.ToolCalls[0].Args["content"])
	if changed {
		out.HostSecretRedaction = api.NewHostSecretRedactionMeta([]api.RedactedSpan{{Field: "content", Start: 0, Length: 10, Kind: api.RedactionKindSecret}})
	}
	return out, changed
}

func redactTestStorageMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		if text, ok := value.(string); ok {
			value = strings.ReplaceAll(text, storageBoundarySecret, "[REDACTED]")
		}
		out[key] = value
	}
	return out
}

func TestToolResultSpillUsesStorageProjection(t *testing.T) {
	dataDir := t.TempDir()
	rawContent := "token=" + storageBoundarySecret + "\n" + strings.Repeat("payload\n", 1024)
	rawArgs := map[string]any{"path": ".env", "token": storageBoundarySecret}
	loop := NewPromptLoop(PromptLoopDeps{
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
			DataDir:    dataDir,
		},
		Closeout: CloseoutDeps{
			HintConfig: loadCoordinatorTestHintConfig(t),
		},
		Projection: ProjectionDeps{
			RedactMessageForStorage: testStorageRedactor,
		},
	})

	projection := loop.Projection.projectToolResultForStorage(context.Background(), rawContent, rawArgs)
	preview := loop.Tools.truncateToolResultForSession(
		t.Context(),
		"read",
		projection,
		rawContent,
		512,
		0,
		&api.Session{ID: "session-1", ProjectID: "project-1"},
	)
	// A capped result is cut from the storage projection, so the inline copy the
	// model and the transcript receive can only carry screened bytes.
	exposure.Absent(t, preview.content, storageBoundarySecret)
	if !strings.Contains(preview.content, "[REDACTED]") {
		t.Fatalf("capped preview is not the storage projection: %q", preview.content)
	}
	if token, _ := projection.args["token"].(string); strings.Contains(token, storageBoundarySecret) {
		t.Fatalf("durable arguments retained raw credential: %q", token)
	}

	hostDataDir := filepath.Join(dataDir, "projects", "project-1")
	spillPaths, err := filepath.Glob(filepath.Join(hostDataDir, "tool-output", "*.txt"))
	testutil.FailErr(t, "find tool-result spill", err)
	if len(spillPaths) != 1 {
		t.Fatalf("spill files = %d want 1", len(spillPaths))
	}
	spill, err := os.ReadFile(spillPaths[0])
	testutil.FailErr(t, "read tool-result spill", err)
	if bytes.Contains(spill, []byte(storageBoundarySecret)) {
		t.Fatalf("raw credential reached spill file %s", spillPaths[0])
	}
	if !bytes.Contains(spill, []byte("[REDACTED]")) {
		t.Fatalf("spill file does not contain the storage-safe projection: %q", spill[:min(len(spill), 200)])
	}
}

func TestTransientMessageRestoresEveryScreenedField(t *testing.T) {
	stored := api.Message{
		ID:           "message-1",
		Content:      "token=[REDACTED]",
		ContentParts: []api.MessageContentPart{{Content: "part=[REDACTED]"}},
		ToolCalls: []api.ToolCall{{
			Args:         map[string]any{"token": "[REDACTED]"},
			ExtraContent: map[string]any{"token": "[REDACTED]"},
		}},
		ToolResult: &api.ToolResult{
			Content:  "result=[REDACTED]",
			ToolArgs: map[string]any{"token": "[REDACTED]"},
		},
		HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{Field: "content", Start: 0, Length: 10, Kind: api.RedactionKindSecret}, {Field: "content", Start: 12, Length: 10, Kind: api.RedactionKindSecret}, {Field: "content", Start: 24, Length: 10, Kind: api.RedactionKindSecret}, {Field: "content", Start: 36, Length: 10, Kind: api.RedactionKindSecret}, {Field: "content", Start: 48, Length: 10, Kind: api.RedactionKindSecret}}),
	}
	raw := stored
	raw.Content = "token=" + storageBoundarySecret
	raw.ContentParts = []api.MessageContentPart{{Content: "part=" + storageBoundarySecret}}
	raw.ToolCalls = []api.ToolCall{{
		Args:         map[string]any{"token": storageBoundarySecret},
		ExtraContent: map[string]any{"token": storageBoundarySecret},
	}}
	raw.ToolResult = &api.ToolResult{
		Content:  "result=" + storageBoundarySecret,
		ToolArgs: map[string]any{"token": storageBoundarySecret},
	}
	raw.HostSecretRedaction = nil

	got := transientMessageFromStored(stored, &raw)
	fields := []string{
		got.Content,
		got.ContentParts[0].Content,
		got.ToolCalls[0].Args["token"].(string),
		got.ToolCalls[0].ExtraContent["token"].(string),
		got.ToolResult.Content,
		got.ToolResult.ToolArgs["token"].(string),
	}
	for _, field := range fields {
		if !strings.Contains(field, storageBoundarySecret) {
			t.Fatalf("transient field was not restored: %+v", got)
		}
	}
	if got.HostSecretRedaction != nil {
		t.Fatalf("raw transient retained durable provenance: %+v", got.HostSecretRedaction)
	}
}

func TestToolResultSecretIsRedactedBeforeEveryDurableConsumer(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sqlStore := storepkg.NewSQL(sqlDB)
	sess, err := sqlStore.Sessions.Create(context.Background(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.WorkspacePath = dir

	var recordedEvidence, evidenceArg, compacted string
	var appended []api.Message
	loop := NewPromptLoop(PromptLoopDeps{
		Projection: ProjectionDeps{
			RedactMessageForStorage: testStorageRedactor,
			AppendMessages: func(ctx context.Context, sessionID string, msgs ...api.Message) error {
				appended = append(appended, msgs...)
				return sqlStore.Transcript.AppendMessages(ctx, sessionID, msgs...)
			},
			UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
				_, err := storetest.ReplaceMessage(ctx, sqlStore.Transcript, sessionID, messageID, msg)
				return err
			},
		},
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
			CommitEvidenceToolResult: func(ctx context.Context, sessionID string, _ *api.Session, toolName string, args map[string]any, output evidence.ToolOutput, _ string, check evidence.DeliveryCheck) (string, string, error) {
				recordedEvidence = output.Body
				evidenceArg, _ = args["token"].(string)
				return sqlStore.Evidence.CommitEvidenceToolOutput(ctx, sessionID, dir, toolName, args, output, "", check)
			},
			CompactToolWire: func(_ context.Context, _ *api.Session, _ string, content string, _ compaction.CompactToolWireOpts) (string, *api.CompactedChunkMeta) {
				compacted = content
				return content, nil
			},
		},
	})
	raw := api.Message{
		ID:      "tool-1",
		Role:    api.MessageRoleTool,
		Content: "token=" + storageBoundarySecret,
		ContentParts: []api.MessageContentPart{{
			Content: "token=" + storageBoundarySecret,
			Origin:  api.MessageOriginTool,
		}},
		ToolResult: &api.ToolResult{
			Tool:     "read",
			Content:  "token=" + storageBoundarySecret,
			ToolArgs: map[string]any{"path": ".env", "token": storageBoundarySecret},
			Outcome:  api.ToolResultOutcomeCompleted,
		},
	}
	last := time.Time{}
	st := &promptLoopTurnState{}
	history, err := loop.Batch.persistClassifiedToolOutcome(
		context.Background(), sess.ID, sess, nil, toolCallOutcome{
			toolName:       "read",
			toolArgs:       raw.ToolResult.ToolArgs,
			toolMsg:        raw,
			handleEligible: true,
		}, &last, st,
	)
	testutil.FailErr(t, "commit storage-safe messages", err)
	history, err = loop.Batch.commitMidTurnNote(context.Background(), sess.ID, history, api.Message{
		ID: "note-1", Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote,
		Visibility: api.MessageVisibilityTranscript, Content: "observed " + storageBoundarySecret,
	}, &last, st)
	testutil.FailErr(t, "commit storage-safe note", err)
	st.history = history

	if strings.Contains(recordedEvidence, storageBoundarySecret) || strings.Contains(evidenceArg, storageBoundarySecret) ||
		strings.Contains(compacted, storageBoundarySecret) {
		t.Fatalf("pre-store consumer saw raw secret: evidence=%q arg=%q compacted=%q", recordedEvidence, evidenceArg, compacted)
	}
	for _, msg := range appended {
		if strings.Contains(msg.Content, storageBoundarySecret) ||
			(len(msg.ContentParts) > 0 && strings.Contains(msg.ContentParts[0].Content, storageBoundarySecret)) ||
			(msg.ToolResult != nil && strings.Contains(msg.ToolResult.Content, storageBoundarySecret)) {
			t.Fatalf("append received raw secret: %+v", msg)
		}
	}
	if len(history) != 2 || !strings.Contains(history[0].Content, storageBoundarySecret) ||
		!strings.Contains(history[1].Content, storageBoundarySecret) ||
		!strings.Contains(history[0].ContentParts[0].Content, storageBoundarySecret) ||
		!strings.Contains(history[0].ToolResult.ToolArgs["token"].(string), storageBoundarySecret) {
		t.Fatalf("next-turn transient overlay missing: %+v", history)
	}
	if history[0].HostSecretRedaction != nil || history[1].HostSecretRedaction != nil {
		t.Fatalf("raw overlay inherited stored-copy provenance: %+v", history)
	}
	if len(st.secretStorageOverlays) != 2 {
		t.Fatalf("overlays = %d want 2", len(st.secretStorageOverlays))
	}
	for id, response := range map[string]*sdkmcp.CallToolResult{
		"structured": {StructuredContent: map[string]any{"url": "https://example.org/" + storageBoundarySecret}},
		"embedded": {Content: []sdkmcp.Content{&sdkmcp.EmbeddedResource{Resource: &sdkmcp.ResourceContents{
			URI: "file:///docs/" + storageBoundarySecret, Text: "hidden " + storageBoundarySecret,
		}}}},
	} {
		rendered := mcp.RenderToolResult(response)
		const note = "fixture host note"
		run := toolInvocation{content: rendered.Body, facts: guidance.ToolResultFacts{HostNote: "\n\n" + note}}
		run.captures.mcpEvidence = rendered.MCP
		run.captures.retrievedFrom = "fixture"
		msg := api.Message{
			ID: id, Role: api.MessageRoleTool, Origin: api.MessageOriginRetrieval, Content: run.content,
			ToolResult: &api.ToolResult{Tool: "mcp_custom_fetch", Content: run.content, Outcome: api.ToolResultOutcomeCompleted},
		}
		recordedEvidence = ""
		_, err := loop.Batch.persistClassifiedToolOutcome(t.Context(), sess.ID, sess, nil, toolCallOutcome{
			toolName: msg.ToolResult.Tool, toolMsg: msg, presentation: run.presentation(msg.Origin, msg.ToolResult.Tool), handleEligible: true,
		}, &last, &promptLoopTurnState{})
		testutil.FailErr(t, "store "+id, err)
		if recordedEvidence == "" || strings.Contains(recordedEvidence, note) || strings.Contains(recordedEvidence, storageBoundarySecret) || strings.Contains(recordedEvidence, "hidden ") {
			t.Fatalf("%s did not record only screened and delivered content", id)
		}
	}
	ledger, err := sqlStore.Evidence.LoadLedger(t.Context(), sess.ID)
	testutil.FailErr(t, "reload stored evidence bodies", err)
	var retained int
	for _, record := range ledger.Handles {
		if record.SourceTool != "mcp_custom_fetch" {
			continue
		}
		body := strings.Join(record.Body, "\n")
		if body == "" || strings.Contains(body, storageBoundarySecret) || strings.Contains(body, "hidden ") || strings.Contains(body, "fixture host note") {
			t.Fatalf("evidence blob %s lost the screened content boundary", record.Handle)
		}
		retained++
	}
	if retained != 2 {
		t.Fatalf("reloaded %d protocol records, want both delivered responses", retained)
	}
	requireSecretNotStored(t, sqlDB, dbPath)

	canonical := append([]api.Message(nil), appended...)
	canonical[0].Diet = &api.MessageDiet{Stamp: "compacted-after-commit"}
	reloaded := st.applySecretStorageOverlays(canonical)
	if !strings.Contains(reloaded[0].Content, storageBoundarySecret) {
		t.Fatalf("reload did not restore one-turn overlay: %+v", reloaded)
	}
	if reloaded[0].Diet == nil || reloaded[0].Diet.Stamp != "compacted-after-commit" {
		t.Fatalf("reload restored stale transient metadata: %+v", reloaded[0])
	}
	st.clearSecretStorageOverlays()
	if strings.Contains(st.history[0].Content, storageBoundarySecret) ||
		strings.Contains(st.history[1].Content, storageBoundarySecret) || len(st.secretStorageOverlays) != 0 {
		t.Fatalf("raw overlay survived decision: history=%+v overlays=%d", st.history, len(st.secretStorageOverlays))
	}
	if st.history[0].HostSecretRedaction == nil || st.history[1].HostSecretRedaction == nil {
		t.Fatalf("canonical redaction provenance was not restored: %+v", st.history)
	}
	if st.history[0].Diet == nil || st.history[0].Diet.Stamp != "compacted-after-commit" {
		t.Fatalf("clear restored stale pre-compaction metadata: %+v", st.history[0])
	}
}

// requireSecretNotStored looks for the secret in the message and search rows and
// in the bytes of the database files.
func requireSecretNotStored(t *testing.T, sqlDB *db.Store, dbPath string) {
	t.Helper()
	var rawRows int
	testutil.FailErr(t, "query transcript and FTS", sqlDB.QueryRowContext(context.Background(), `
		SELECT
			(SELECT count(*) FROM messages WHERE instr(content, ?) > 0 OR instr(content_parts_json, ?) > 0 OR instr(tool_result_json, ?) > 0) +
			(SELECT count(*) FROM messages_fts WHERE instr(content, ?) > 0) +
			(SELECT count(*) FROM evidence_fts WHERE instr(snippet, ?) > 0 OR instr(path, ?) > 0 OR instr(url, ?) > 0)
	`, storageBoundarySecret, storageBoundarySecret, storageBoundarySecret, storageBoundarySecret,
		storageBoundarySecret, storageBoundarySecret, storageBoundarySecret).Scan(&rawRows))
	if rawRows != 0 {
		t.Fatalf("raw secret reached transcript or FTS rows: %d", rawRows)
	}
	for _, path := range []string{dbPath, dbPath + "-wal"} {
		data, readErr := os.ReadFile(path)
		if readErr != nil && !os.IsNotExist(readErr) {
			testutil.FailErr(t, "read sqlite file", readErr)
		}
		if bytes.Contains(data, []byte(storageBoundarySecret)) {
			t.Fatalf("raw secret reached SQLite storage file %s", path)
		}
	}
}

type capturingSecretOverlayLLM struct {
	requests []modelcall.CompletionRequest
}

func (c *capturingSecretOverlayLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "ok"}, nil
}

func (c *capturingSecretOverlayLLM) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.requests = append(c.requests, req)
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: "ok", Done: true}
	close(ch)
	return ch, nil
}

func TestSecretStorageOverlayIsVisibleToExactlyOneModelRequest(t *testing.T) {
	client := &capturingSecretOverlayLLM{}
	stored := api.Message{ID: "tool-1", Role: api.MessageRoleTool, Content: "token=[REDACTED]"}
	transient := api.Message{ID: "tool-1", Role: api.MessageRoleTool, Content: "token=" + storageBoundarySecret}
	st := &promptLoopTurnState{history: []api.Message{transient}}
	st.rememberSecretStorageOverlay(stored, transient)
	loop := NewPromptLoop(PromptLoopDeps{
		Model: ModelDeps{
			LLM: client,
		},
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})
	sess := &api.Session{ID: "sess", ParentSessionID: "parent"}
	_, _, err := loop.Model.completeStream(context.Background(), sess, sess.ID, st.history, "worker", 0, 2, false, st, nil)
	testutil.FailErr(t, "first model request", err)
	_, _, err = loop.Model.completeStream(context.Background(), sess, sess.ID, st.history, "worker", 1, 2, false, st, nil)
	testutil.FailErr(t, "second model request", err)
	if len(client.requests) != 2 {
		t.Fatalf("requests = %d want 2", len(client.requests))
	}
	if !strings.Contains(client.requests[0].Messages[0].Content, storageBoundarySecret) {
		t.Fatalf("first request missed transient secret: %+v", client.requests[0].Messages)
	}
	if strings.Contains(client.requests[1].Messages[0].Content, storageBoundarySecret) ||
		client.requests[1].Messages[0].Content != stored.Content {
		t.Fatalf("second request retained transient secret: %+v", client.requests[1].Messages)
	}
}

type assistantSecretOverlayLLM struct {
	requests []modelcall.CompletionRequest
}

func (c *assistantSecretOverlayLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "ok"}, nil
}

func (c *assistantSecretOverlayLLM) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.requests = append(c.requests, req)
	ch := make(chan modelcall.StreamChunk, 1)
	if len(c.requests) == 1 {
		ch <- modelcall.StreamChunk{ToolCalls: []api.ToolCall{{
			ID: "call-write", Name: "write",
			Args: map[string]any{"path": "Dockerfile", "content": "TOKEN=" + storageBoundarySecret},
		}}, Done: true}
	} else {
		ch <- modelcall.StreamChunk{Content: "ok", Done: true}
	}
	close(ch)
	return ch, nil
}

func TestAssistantToolCallSecretIsStoredRedactedAndSentOnce(t *testing.T) {
	client := &assistantSecretOverlayLLM{}
	var updates []api.Message
	loop := NewPromptLoop(PromptLoopDeps{
		Model: ModelDeps{
			LLM: client,
		},
		Projection: ProjectionDeps{
			RedactMessageForStorage: testStorageRedactor,
			AppendMessages:          func(_ context.Context, _ string, _ ...api.Message) error { return nil },
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				updates = append(updates, msg)
				return nil
			},
		},
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})
	st := &promptLoopTurnState{}
	sess := &api.Session{ID: "sess", ParentSessionID: "parent"}
	assistant, completion, err := loop.Model.runAssistantStreamTurn(
		context.Background(), sess.ID, sess, nil, st, "worker", 0, 3, false,
	)
	testutil.FailErr(t, "assistant tool-call turn", err)
	if len(completion.ToolCalls) != 1 || !messageCarriesStorageSecret(assistant) {
		t.Fatalf("execution copy lost raw tool call: %+v", assistant.ToolCalls)
	}
	if len(updates) == 0 || messageCarriesStorageSecret(updates[len(updates)-1]) {
		t.Fatalf("stored assistant update retained raw tool call: %+v", updates)
	}
	if updates[len(updates)-1].HostSecretRedaction == nil {
		t.Fatalf("stored assistant update lacks redaction provenance: %+v", updates[len(updates)-1])
	}
	canonical := updates[len(updates)-1]
	canonical.Visibility = api.MessageVisibilityTranscript
	st.history = st.applySecretStorageOverlays([]api.Message{canonical})
	if st.history[0].Visibility != api.MessageVisibilityTranscript || !messageCarriesStorageSecret(st.history[0]) {
		t.Fatalf("reloaded assistant overlay lost canonical metadata or raw args: %+v", st.history[0])
	}

	_, _, err = loop.Model.completeStream(context.Background(), sess, sess.ID, st.history, "worker", 1, 3, false, st, nil)
	testutil.FailErr(t, "first follow-up request", err)
	_, _, err = loop.Model.completeStream(context.Background(), sess, sess.ID, st.history, "worker", 2, 3, false, st, nil)
	testutil.FailErr(t, "second follow-up request", err)
	if len(client.requests) != 3 {
		t.Fatalf("requests = %d want 3", len(client.requests))
	}
	if !messageCarriesStorageSecret(client.requests[1].Messages[0]) {
		t.Fatalf("first follow-up missed one-request raw overlay: %+v", client.requests[1].Messages)
	}
	if messageCarriesStorageSecret(client.requests[2].Messages[0]) {
		t.Fatalf("second follow-up retained raw tool call: %+v", client.requests[2].Messages)
	}
}

func messageCarriesStorageSecret(msg api.Message) bool {
	for _, call := range msg.ToolCalls {
		for _, value := range call.Args {
			if text, ok := value.(string); ok && strings.Contains(text, storageBoundarySecret) {
				return true
			}
		}
	}
	return false
}

// TestTransientStorageOverlayRespectsWireCapAndNeverResurrectsRejection verifies
// that when host storage redaction shortens a tool result, post-enrichment
// handle tagging + transient overlay restoration:
//  1. keeps the final allowed transient projection strictly <= effectiveMaxBytes
//     while preserving valid structured JSON, handles, and durable redaction; and
//  2. never resurrects raw bytes when a delivery is rejected with TOOL_RESULT_TOO_LARGE.
func TestTransientStorageOverlayRespectsWireCapAndNeverResurrectsRejection(t *testing.T) {
	sess := &api.Session{ID: "s-transient-cap", ProjectID: "p-transient-cap"}
	longRawSecret := storageBoundarySecret + strings.Repeat("SECRET_PAD_", 18) // ~220 bytes longer than placeholder
	redactor := func(_ context.Context, msg api.Message) (api.Message, bool) {
		out := msg
		out.Content = strings.ReplaceAll(msg.Content, longRawSecret, "[REDACTED]")
		if msg.ToolResult != nil {
			clone := *msg.ToolResult
			clone.Content = strings.ReplaceAll(msg.ToolResult.Content, longRawSecret, "[REDACTED]")
			out.ToolResult = &clone
		}
		changed := out.Content != msg.Content || (out.ToolResult != nil && msg.ToolResult != nil && out.ToolResult.Content != msg.ToolResult.Content)
		if changed {
			out.HostSecretRedaction = api.NewHostSecretRedactionMeta([]api.RedactedSpan{{Field: "content", Start: 0, Length: 10, Kind: api.RedactionKindSecret}})
		}
		return out, changed
	}

	buildTestLoop := func(maxBytes int, appended *[]api.Message) *PromptLoop {
		return NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
					return settings.SessionLimits{MaxToolResultBytes: maxBytes, MaxToolSpillBytes: 64 << 10}, nil
				},
			},
			Projection: ProjectionDeps{
				RedactMessageForStorage: redactor,
				AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
					*appended = append(*appended, msgs...)
					return nil
				},
			},
			Tools: ToolsDeps{
				CommitEvidenceToolResult: func(_ context.Context, _ string, _ *api.Session, _ string, _ map[string]any, output evidence.ToolOutput, _ string, _ evidence.DeliveryCheck) (string, string, error) {
					return "command#1", output.Body, nil
				},
			},
		})
	}

	// 1. Near-cap command JSON: redacted stored row fits easily, while raw
	//    transient row + handle + data header exceeds 380 bytes and must be
	//    fitted cleanly (valid JSON, <= 380 bytes) while durable storage stays redacted.
	t.Run("near_cap_transient_fitted_and_durable_redaction_preserved", func(t *testing.T) {
		const capBytes = 380
		var appended []api.Message
		loop := buildTestLoop(capBytes, &appended)
		rawBody := `{"stdout":"SENTINEL ` + longRawSecret + ` ` + strings.Repeat("tail ", 40) + `","status":0}`
		rawMsg := api.Message{
			ID:        "tool-near-cap",
			Role:      api.MessageRoleTool,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			Content:   rawBody,
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: "tc-near",
				Content:    rawBody,
				Outcome:    api.ToolResultOutcomeCompleted,
			},
		}
		last := time.Time{}
		st := &promptLoopTurnState{limits: settings.SessionLimits{MaxToolResultBytes: capBytes}}
		history, err := loop.Batch.persistClassifiedToolOutcome(context.Background(), sess.ID, sess, nil, toolCallOutcome{
			toolName:       "command",
			toolMsg:        rawMsg,
			handleEligible: true,
		}, &last, st)
		testutil.FailErr(t, "persist near-cap command outcome", err)
		if len(appended) != 1 {
			t.Fatalf("appended = %d want 1", len(appended))
		}
		if strings.Contains(appended[0].Content, longRawSecret) || strings.Contains(appended[0].ToolResult.Content, longRawSecret) {
			t.Fatalf("durable stored row leaked raw secret: %q", appended[0].Content)
		}
		if gotStored := toolWireProjectionBytes(appended[0]); gotStored > capBytes {
			t.Fatalf("durable stored projected wire bytes = %d exceeds cap %d", gotStored, capBytes)
		}
		if len(history) != 1 {
			t.Fatalf("history = %d want 1", len(history))
		}
		if gotTransient := toolWireProjectionBytes(history[0]); gotTransient > capBytes {
			t.Fatalf("transient projected wire bytes = %d exceeds cap %d", gotTransient, capBytes)
		}
		if !strings.Contains(history[0].Content, "SENTINEL") {
			t.Fatalf("transient projection lost output sentinel: %q", history[0].Content)
		}
		if !strings.Contains(history[0].Content, storageBoundarySecret) {
			t.Fatalf("transient projection should retain raw secret prefix for outbound screening: %q", history[0].Content)
		}
	})

	// 2. Rejected delivery: when cap (140 bytes) cannot fit the raw structured
	//    JSON + handles, stored becomes a bounded TOOL_RESULT_TOO_LARGE refusal
	//    and applySecretStorageOverlays NEVER resurrects raw secret bytes.
	t.Run("rejected_delivery_never_resurrected_with_raw_bytes", func(t *testing.T) {
		const capBytes = 140
		var appended []api.Message
		loop := buildTestLoop(capBytes, &appended)
		// Unshrinkable metadata exceeds capBytes even after stdout shrinking, so
		// delivery must fail closed as TOOL_RESULT_TOO_LARGE and never resurrect raw bytes.
		rawBody := `{"stdout":"` + longRawSecret + `","meta":"` + strings.Repeat("m", 140) + `","status":0}`
		rawMsg := api.Message{
			ID:        "tool-reject-cap",
			Role:      api.MessageRoleTool,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			Content:   rawBody,
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: "tc-rej",
				Content:    rawBody,
				Outcome:    api.ToolResultOutcomeCompleted,
			},
		}
		last := time.Time{}
		st := &promptLoopTurnState{limits: settings.SessionLimits{MaxToolResultBytes: capBytes}}
		history, err := loop.Batch.persistClassifiedToolOutcome(context.Background(), sess.ID, sess, nil, toolCallOutcome{
			toolName:       "command",
			toolMsg:        rawMsg,
			handleEligible: true,
		}, &last, st)
		testutil.FailErr(t, "persist rejected cap outcome", err)
		if len(appended) != 1 || appended[0].ToolResult == nil || appended[0].ToolResult.Outcome != api.ToolResultOutcomeRejected {
			t.Fatalf("expected rejected durable row, got %+v", appended)
		}
		if strings.Contains(appended[0].Content, longRawSecret) || strings.Contains(appended[0].Content, storageBoundarySecret) {
			t.Fatalf("rejected durable row leaked raw secret: %q", appended[0].Content)
		}
		reloaded := st.applySecretStorageOverlays(history)
		if len(reloaded) != 1 || reloaded[0].ToolResult == nil || reloaded[0].ToolResult.Outcome != api.ToolResultOutcomeRejected {
			t.Fatalf("overlay resurrected rejected delivery: %+v", reloaded)
		}
		if strings.Contains(reloaded[0].Content, longRawSecret) || strings.Contains(reloaded[0].Content, storageBoundarySecret) {
			t.Fatalf("overlay leaked raw secret onto rejected delivery: %q", reloaded[0].Content)
		}
		if gotBytes := toolWireProjectionBytes(reloaded[0]); gotBytes > capBytes {
			t.Fatalf("rejected delivery wire bytes = %d exceeds cap %d", gotBytes, capBytes)
		}
	})
}
