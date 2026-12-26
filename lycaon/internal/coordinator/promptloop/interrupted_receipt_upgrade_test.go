package promptloop_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUpgradedReleasedChatAgreesOnInterruptedAndNeverStartedReceipts(t *testing.T) {
	anchortestsetup.Install()
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released 1.0.2 store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))

	source, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	_, err = source.ExecContext(t.Context(), `
		INSERT INTO projects(id,last_opened_at,created_at)
		VALUES('fixture-project','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO sessions(id,project_id,owner_person_id,posture,created_at,activity_at,updated_at)
		VALUES('fixture-session','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO invocation_receipts (
			id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest,
			owner, lifecycle, reversibility, evidence_policy, recovery_policy,
			status, invoked, evidence_kind, failure_code, failure_class, failure_retryable,
			failure_owner_ref, started_at, settled_at
		) VALUES
			('int-cmd', 'fixture-project', 'fixture-session', 'tc-int-cmd', 'command', 'cd', 'ad-1', 'command', 'effect_attempt', 'irreversible', 'attempt', 'abandon', 'interrupted', 0, 'recovery', 'TOOL_OWNER_INTERRUPTED', 'interrupted', 1, 'command', '2026-01-01T00:00:01Z', '2026-01-01T00:00:05Z'),
			('rej-cmd', 'fixture-project', 'fixture-session', 'tc-rej-cmd', 'command', 'cd', 'ad-2', 'command', 'effect_attempt', 'irreversible', 'attempt', 'abandon', 'rejected', 0, 'rejection', 'COMMAND_NOT_FOUND', 'host_rejection', 0, 'command', '2026-01-01T00:00:02Z', '2026-01-01T00:00:02Z'),
			('rej-write', 'fixture-project', 'fixture-session', 'tc-rej-write', 'write', 'cd', 'ad-3', 'filesystem', 'effect_attempt', 'reversible', 'attempt', 'abandon', 'rejected', 0, 'rejection', 'PROGRESS_MISSING', 'host_rejection', 0, 'filesystem', '2026-01-01T00:00:03Z', '2026-01-01T00:00:03Z');
		INSERT INTO session_entries(id, session_id, ord, resource_kind, resource_id, created_at)
		VALUES
			('msg-user', 'fixture-session', 1, 'utterance', 'msg-user', '2026-01-01T00:00:00Z'),
			('msg-asst', 'fixture-session', 2, 'utterance', 'msg-asst', '2026-01-01T00:00:01Z'),
			('msg-int-cmd', 'fixture-session', 3, 'utterance', 'msg-int-cmd', '2026-01-01T00:00:05Z'),
			('msg-rej-cmd', 'fixture-session', 4, 'utterance', 'msg-rej-cmd', '2026-01-01T00:00:05Z'),
			('msg-rej-write', 'fixture-session', 5, 'utterance', 'msg-rej-write', '2026-01-01T00:00:05Z'),
			('msg-orphan-int', 'fixture-session', 6, 'utterance', 'msg-orphan-int', '2026-01-01T00:00:05Z');
		INSERT INTO messages(id, entry_id, session_id, role, content, origin, authority, trust_tier, ord, seq, ts)
		VALUES
			('msg-user', 'msg-user', 'fixture-session', 'user', 'Run deploy and update notes', 'user', 'user', 'trusted', 1, 1, '2026-01-01T00:00:00Z'),
			('msg-asst', 'msg-asst', 'fixture-session', 'assistant', '', 'model', 'none', 'trusted', 2, 2, '2026-01-01T00:00:01Z');
		INSERT INTO messages(id, entry_id, session_id, role, content, tool_result_json, origin, authority, trust_tier, ord, seq, ts)
		VALUES
			('msg-int-cmd', 'msg-int-cmd', 'fixture-session', 'tool', 'interrupted deploy', '{"content":"interrupted deploy","tool":"command","tool_call_id":"tc-int-cmd","assistant_message_id":"msg-asst","tool_args":{"command":"deploy.sh","cwd":"."},"outcome":"error","codes":["TOOL_OWNER_INTERRUPTED"],"invocation":{"id":"int-cmd","tool":"command","tool_call_id":"tc-int-cmd","contract_digest":"cd","args_digest":"ad-1","owner":"command","lifecycle":"effect_attempt","reversibility":"irreversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"interrupted","invoked":false,"evidence":{"kind":"recovery"},"failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true,"owner_ref":"command"},"started_at":"2026-01-01T00:00:01Z","settled_at":"2026-01-01T00:00:05Z"}}', 'tool', 'none', 'untrusted', 3, 3, '2026-01-01T00:00:05Z'),
			('msg-rej-cmd', 'msg-rej-cmd', 'fixture-session', 'tool', 'command not found', '{"content":"command not found","tool":"command","tool_call_id":"tc-rej-cmd","assistant_message_id":"msg-asst","tool_args":{"command":"missing-bin","cwd":"."},"outcome":"rejected","codes":["COMMAND_NOT_FOUND"],"invocation":{"id":"rej-cmd","tool":"command","tool_call_id":"tc-rej-cmd","contract_digest":"cd","args_digest":"ad-2","owner":"command","lifecycle":"effect_attempt","reversibility":"irreversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"rejected","invoked":false,"evidence":{"kind":"rejection"},"failure":{"code":"COMMAND_NOT_FOUND","class":"host_rejection","retryable":false,"owner_ref":"command"},"started_at":"2026-01-01T00:00:02Z","settled_at":"2026-01-01T00:00:02Z"}}', 'tool', 'none', 'untrusted', 4, 4, '2026-01-01T00:00:05Z'),
			('msg-rej-write', 'msg-rej-write', 'fixture-session', 'tool', 'progress missing', '{"content":"progress missing","tool":"write","tool_call_id":"tc-rej-write","assistant_message_id":"msg-asst","tool_args":{"path":"notes.txt"},"outcome":"rejected","codes":["PROGRESS_MISSING"],"invocation":{"id":"rej-write","tool":"write","tool_call_id":"tc-rej-write","contract_digest":"cd","args_digest":"ad-3","owner":"filesystem","lifecycle":"effect_attempt","reversibility":"reversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"rejected","invoked":false,"evidence":{"kind":"rejection"},"failure":{"code":"PROGRESS_MISSING","class":"host_rejection","retryable":false,"owner_ref":"filesystem"},"started_at":"2026-01-01T00:00:03Z","settled_at":"2026-01-01T00:00:03Z"}}', 'tool', 'none', 'untrusted', 5, 5, '2026-01-01T00:00:05Z'),
			('msg-orphan-int', 'msg-orphan-int', 'fixture-session', 'tool', 'orphan interrupted', '{"content":"orphan interrupted","tool":"write","tool_call_id":"tc-orphan-int","assistant_message_id":"msg-asst","tool_args":{"path":"orphan.txt"},"outcome":"error","codes":["TOOL_OWNER_INTERRUPTED"],"invocation":{"id":"gone-receipt","tool":"write","tool_call_id":"tc-orphan-int","contract_digest":"cd","args_digest":"ad-4","owner":"filesystem","lifecycle":"effect_attempt","reversibility":"reversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"interrupted","invoked":false,"evidence":{"kind":"recovery"},"failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true,"owner_ref":"filesystem"},"started_at":"2026-01-01T00:00:04Z","settled_at":"2026-01-01T00:00:05Z"}}', 'tool', 'none', 'untrusted', 6, 6, '2026-01-01T00:00:05Z');
		INSERT INTO compaction_views(session_id, generation, view_json, covered_through_ord, covered_through_message_id, source_seq, created_at)
		VALUES('fixture-session', 1, '{"format":1,"messages":[{"id":"msg-int-cmd","role":"tool","tool_result":{"invocation":{"id":"int-cmd","status":"interrupted","invoked":false}}}]}', 3, 'msg-int-cmd', 3, '2026-01-01T00:00:05Z');`)
	testutil.FailErr(t, "seed released chat and receipts", err)
	testutil.FailErr(t, "close released store", source.Close())

	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(t.Context(), path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()

	// 1. Ledger agrees: interrupted call has unknown invoked and retryable=false;
	// never-started calls keep invoked=false.
	ledgerList, err := invocation.NewSQLRecorder(upgraded).ListSession(t.Context(), "fixture-session")
	testutil.FailErr(t, "list upgraded ledger receipts", err)
	ledgerByID := make(map[string]api.InvocationReceipt, len(ledgerList))
	for _, r := range ledgerList {
		ledgerByID[r.ID] = r
	}
	intLedger := ledgerByID["int-cmd"]
	if !intLedger.InvokedUnknown() || !intLedger.OwnerStarted || intLedger.Failure == nil || intLedger.Failure.Retryable {
		t.Fatalf("ledger int-cmd = %+v, want unknown invoked, owner_started=true, retryable=false", intLedger)
	}
	for _, id := range []string{"rej-cmd", "rej-write"} {
		rejLedger := ledgerByID[id]
		if !rejLedger.NotInvoked() || rejLedger.OwnerStarted {
			t.Fatalf("ledger %s = %+v, want invoked=false, owner_started=false", id, rejLedger)
		}
	}

	// 2. Reopened chat agrees, and unrelated fields are untouched.
	messages, err := store.ReadMessages(t.Context(), db.New(upgraded), "fixture-session")
	testutil.FailErr(t, "reopen upgraded chat", err)
	msgByID := make(map[string]api.Message, len(messages))
	for _, m := range messages {
		msgByID[m.ID] = m
	}
	intMsg := msgByID["msg-int-cmd"]
	if intMsg.ToolResult == nil || intMsg.ToolResult.Invocation == nil || !intMsg.ToolResult.Invocation.InvokedUnknown() || !intMsg.ToolResult.Invocation.OwnerStarted || intMsg.ToolResult.Invocation.Failure == nil || intMsg.ToolResult.Invocation.Failure.Retryable {
		t.Fatalf("reopened msg-int-cmd = %+v, want unknown invoked, owner_started=true, retryable=false", intMsg.ToolResult)
	}
	if intMsg.Content != "interrupted deploy" || intMsg.ToolResult.ToolArgs["command"] != "deploy.sh" {
		t.Fatalf("reopened msg-int-cmd mutated unrelated fields: content=%q args=%+v", intMsg.Content, intMsg.ToolResult.ToolArgs)
	}
	orphanMsg := msgByID["msg-orphan-int"]
	if orphanMsg.ToolResult == nil || orphanMsg.ToolResult.Invocation == nil || !orphanMsg.ToolResult.Invocation.InvokedUnknown() || !orphanMsg.ToolResult.Invocation.OwnerStarted || orphanMsg.ToolResult.Invocation.Failure == nil || orphanMsg.ToolResult.Invocation.Failure.Retryable {
		t.Fatalf("reopened msg-orphan-int = %+v, want unknown invoked, owner_started=true, retryable=false", orphanMsg.ToolResult)
	}
	for _, id := range []string{"msg-rej-cmd", "msg-rej-write"} {
		rejMsg := msgByID[id]
		if rejMsg.ToolResult == nil || rejMsg.ToolResult.Invocation == nil || !rejMsg.ToolResult.Invocation.NotInvoked() || rejMsg.ToolResult.Invocation.OwnerStarted {
			t.Fatalf("reopened %s = %+v, want invoked=false, owner_started=false", id, rejMsg.ToolResult)
		}
	}

	// Stale compaction view referencing the interrupted receipt was invalidated.
	var staleViews int
	testutil.FailErr(t, "count compaction views", upgraded.QueryRow(`SELECT COUNT(*) FROM compaction_views WHERE session_id='fixture-session'`).Scan(&staleViews))
	if staleViews != 0 {
		t.Fatalf("stale compaction_views remaining = %d, want 0", staleViews)
	}

	// 3. Model tool feedback projection agrees.
	projected := transcript.Project(messages)
	projByID := make(map[string]api.Message, len(projected))
	for _, m := range projected {
		projByID[m.ID] = m
	}
	for _, id := range []string{"msg-int-cmd", "msg-orphan-int"} {
		content := projByID[id].Content
		if !strings.Contains(content, `"status":"interrupted"`) || strings.Contains(content, `"invoked":false`) {
			t.Fatalf("projected tool feedback for %s falsely claims invoked=false or omits status: %s", id, content)
		}
	}
	for _, id := range []string{"msg-rej-cmd", "msg-rej-write"} {
		content := projByID[id].Content
		if !strings.Contains(content, `"status":"rejected"`) || !strings.Contains(content, `"invoked":false`) {
			t.Fatalf("projected tool feedback for %s lost invoked=false: %s", id, content)
		}
	}
	var fbEnvelope struct {
		Invocation struct {
			Status  string `json:"status"`
			Invoked *bool  `json:"invoked"`
		} `json:"invocation"`
	}
	for _, part := range projByID["msg-int-cmd"].ContentParts {
		if part.Source == api.ContentSourceToolFeedback {
			testutil.FailErr(t, "decode projected feedback envelope", json.Unmarshal([]byte(part.Content), &fbEnvelope))
			if fbEnvelope.Invocation.Status != "interrupted" || fbEnvelope.Invocation.Invoked != nil {
				t.Fatalf("decoded feedback invocation for msg-int-cmd = %+v, want status=interrupted invoked=nil", fbEnvelope.Invocation)
			}
		}
	}

	// 4. Execution-state message rendered for the model agrees.
	rendered := inject.RenderExecutionStateMessage(t.Context(), promptstest.InjectRenderer(t), "fixture-session", messages, "")
	for _, want := range []string{
		"call=tc-int-cmd status=interrupted invoked=unknown",
		"call=tc-rej-cmd status=rejected invoked=false",
		"call=tc-rej-write path=\"notes.txt\" did not execute (PROGRESS_MISSING).",
	} {
		if !strings.Contains(rendered.Content, want) {
			t.Errorf("execution state missing %q:\n%s", want, rendered.Content)
		}
	}
	if strings.Contains(rendered.Content, "call=tc-int-cmd status=interrupted invoked=false") {
		t.Fatalf("execution state still claimed interrupted call never ran:\n%s", rendered.Content)
	}
}
