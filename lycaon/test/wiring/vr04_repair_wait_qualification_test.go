package wiring

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func vr04HostCounts(t *testing.T, h *Harness, sessionID string) (approvals, checkpoints, leases int) {
	t.Helper()
	testutil.FailErr(t, "query approval_operations", h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM approval_operations WHERE session_id = ?`, sessionID).Scan(&approvals))
	testutil.FailErr(t, "query checkpoints", h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM checkpoints WHERE session_id = ?`, sessionID).Scan(&checkpoints))
	testutil.FailErr(t, "query wait_leases", h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM wait_leases WHERE session_id = ?`, sessionID).Scan(&leases))
	return approvals, checkpoints, leases
}

var vr04RepairTokenRE = regexp.MustCompile(`\[repair-note:\s*([^\s\]]+)\]`)

func extractRepairToken(req modelcall.CompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if m := vr04RepairTokenRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func countAgentNotes(msgs []wire.Message) int {
	n := 0
	for _, m := range msgs {
		if wire.IsAgentNoteMessage(m) {
			n++
		}
	}
	return n
}

func countToolResultsByName(msgs []wire.Message, tool string) int {
	n := 0
	for _, m := range msgs {
		if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.Tool == tool {
			n++
		}
	}
	return n
}

// A7 · Correction without replay (succeeds, fails, refused before launch) + ack loss replay:
// Verifies 1 original call receipt, 1 execution if admitted (0 if refused before launch),
// 1 published note, 0 extra commands or approvals due to repair, no duplicate provider
// call/result pairs, and ordinary work + closeout follow cleanly.
func TestVR04_A7_CorrectionWithoutReplayAndAckLoss(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	for _, tc := range []struct {
		name           string
		toolArgs       func() map[string]any
		wantExecutions int
	}{
		{
			name: "original_call_succeeds",
			toolArgs: func() map[string]any {
				return map[string]any{"command": "sh run_ok.sh"}
			},
			wantExecutions: 1,
		},
		{
			name: "original_call_fails",
			toolArgs: func() map[string]any {
				return map[string]any{"command": "sh run_fail.sh"}
			},
			wantExecutions: 1,
		},
		{
			name: "original_call_refused_before_launch",
			toolArgs: func() map[string]any {
				return map[string]any{
					"command":      "sh run_ok.sh",
					"objective_id": "p1", // rejected BeforeEffect because verification:true is omitted
				}
			},
			wantExecutions: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projDir := t.TempDir()
			testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("alpha\nbeta\n"), 0o644))
			counterFile := filepath.Join(projDir, "exec.count")
			vr04WriteScript(t, projDir, "run_ok.sh", fmt.Sprintf("#!/bin/sh\necho run >> %q\necho ok-body\nexit 0\n", counterFile))
			vr04WriteScript(t, projDir, "run_fail.sh", fmt.Sprintf("#!/bin/sh\necho run >> %q\necho fail-body\nexit 3\n", counterFile))

			var repairToken string
			repairedBody := "Running the step now [notes.txt:1]."

			script := &vr04ScriptLLM{steps: []vr04Step{
				{
					// Step 1: Establish citable evidence.
					calls: func(modelcall.CompletionRequest) []wire.ToolCall {
						return []wire.ToolCall{{ID: "a7-read", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
					},
				},
				{
					// Step 2: Tool-bearing turn with uncited mid-turn note -> withheld with token.
					text: func(modelcall.CompletionRequest) string { return "Running the step now." },
					calls: func(modelcall.CompletionRequest) []wire.ToolCall {
						return []wire.ToolCall{{ID: "a7-op", Name: "command", Args: tc.toolArgs()}}
					},
				},
				{
					// Step 3: Citation-only repair using the emitted token.
					text: func(req modelcall.CompletionRequest) string {
						repairToken = extractRepairToken(req)
						if repairToken == "" {
							return "MISSING_TOKEN"
						}
						return "[repair-note: " + repairToken + "]\n" + repairedBody
					},
				},
				{
					// Step 4: Replay the exact same repair after simulated ack loss (idempotent).
					text: func(modelcall.CompletionRequest) string {
						return "[repair-note: " + repairToken + "]\n" + repairedBody
					},
				},
				{
					// Step 5: Ordinary work and closeout follow cleanly.
					text: func(modelcall.CompletionRequest) string {
						return "Completed ordinary closeout [notes.txt:2]."
					},
				},
			}}

			h := BuildForTest(t, WithLLMClient(script))
			sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
			testutil.FailErr(t, "create session", err)
			AttachDefaultAmbient(t, h, t.Context(), sess.ID)

			_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Read notes and run step.")
			testutil.FailErr(t, "prompt", err)

			if repairToken == "" {
				t.Fatalf("A7(%s): expected repair token in MID_TURN_NOTE_UNGROUNDED feedback", tc.name)
			}

			// Exact execution count via side-effect counter file.
			gotExec := 0
			if raw, err := os.ReadFile(counterFile); err == nil {
				for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
					if strings.TrimSpace(line) != "" {
						gotExec++
					}
				}
			}
			if gotExec != tc.wantExecutions {
				t.Fatalf("A7(%s): executions = %d, want %d", tc.name, gotExec, tc.wantExecutions)
			}

			msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
			testutil.FailErr(t, "get messages", err)
			// Exactly 2 command call receipts (cat -n notes.txt + the 1 op), 1 published agent note, 0 extra commands.
			if cmdReceipts := countToolResultsByName(msgs, "command"); cmdReceipts != 2 {
				t.Fatalf("A7(%s): command receipts = %d, want 2 (1 setup + 1 op, 0 replay)", tc.name, cmdReceipts)
			}
			if notes := countAgentNotes(msgs); notes != 1 {
				t.Fatalf("A7(%s): published notes = %d, want 1", tc.name, notes)
			}
			// No duplicate provider tool_call_id pairs.
			seenCalls := map[string]int{}
			for _, m := range msgs {
				if m.Role == wire.MessageRoleTool && m.ToolResult != nil {
					seenCalls[m.ToolResult.ToolCallID]++
					if seenCalls[m.ToolResult.ToolCallID] > 1 {
						t.Fatalf("A7(%s): duplicate tool_result for call_id %s", tc.name, m.ToolResult.ToolCallID)
					}
				}
			}
			dbApprovals, dbCheckpoints, dbLeases := vr04HostCounts(t, h, sess.ID)
			if dbApprovals != 0 || dbCheckpoints != 0 || dbLeases != 0 {
				t.Fatalf("A7(%s): unexpected durable host counts: approvals=%d checkpoints=%d leases=%d", tc.name, dbApprovals, dbCheckpoints, dbLeases)
			}
			t.Logf("A7(%s): receipts=1 executions=%d db_approvals=%d db_checkpoints=%d publications=1 db_leases=%d", tc.name, gotExec, dbApprovals, dbCheckpoints, dbLeases)
		})
	}
}

// A8 · Recovery & legacy:
// TRUE SQLite close + reopen + coordinator reconstruction for BOTH pending and
// accepted retries (including after evidence eviction), legacy rows without
// objective bindings, stale correction, and different intent getting no
// inherited repair.
func TestVR04_A8_RecoveryRestartEvictionAndLegacy(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")

	t.Run("sqlite_close_reopen_pending_and_accepted_after_eviction", func(t *testing.T) {
		stateDir := t.TempDir()
		CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("line1\nline2\n"), 0o644))
		execCounter := filepath.Join(projDir, "a8_exec.count")
		vr04WriteScript(t, projDir, "a8_run.sh", fmt.Sprintf("#!/bin/sh\necho run >> %q\necho done\nexit 0\n", execCounter))

		var sessionID string
		var token string
		repairedBody := "Uncited update [notes.txt:1]."

		// Boot 1: Create durable pending repair row, then interrupt and close SQLite cleanly.
		t.Run("boot1_create_pending_repair", func(t *testing.T) {
			script := &vr04ScriptLLM{steps: []vr04Step{
				{
					calls: func(modelcall.CompletionRequest) []wire.ToolCall {
						return []wire.ToolCall{{ID: "a8-read", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
					},
				},
				{
					text: func(modelcall.CompletionRequest) string { return "Uncited update." },
					calls: func(modelcall.CompletionRequest) []wire.ToolCall {
						return []wire.ToolCall{{ID: "a8-cmd", Name: "command", Args: map[string]any{"command": "sh a8_run.sh"}}}
					},
				},
				{
					text: func(req modelcall.CompletionRequest) string {
						token = extractRepairToken(req)
						return ""
					},
				},
			}}
			interrupting := &vr04InterruptAfterTokenLLM{inner: script, tokenOut: &token, interruptOnStep: 2}
			h1 := BuildForTestAt(t, stateDir, WithLLMClient(interrupting))
			sess, err := h1.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
			testutil.FailErr(t, "create session", err)
			sessionID = sess.ID
			AttachDefaultAmbient(t, h1, t.Context(), sess.ID)

			_, _ = h1.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Inspect notes and run command.")
			pending, err := h1.Store.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(t.Context(), sess.ID)
			testutil.FailErr(t, "get pending repair before close", err)
			if pending == nil || pending.Token == "" {
				t.Fatalf("expected pending repair row persisted in SQLite before close, got %+v", pending)
			}
			token = pending.Token
			t.Logf("A8 boot1 persisted pending token=%s carrier=%s", pending.Token, pending.CarrierID)
		})

		// Boot 2: Reopen SQLite, reconstruct coordinator, and ACTUALLY deliver the
		// PENDING same-intent [repair-note: <token>] correction via LoopWake!
		t.Run("boot2_reopen_and_publish_pending_retry_same_intent", func(t *testing.T) {
			script := &vr04ScriptLLM{steps: []vr04Step{
				{
					text: func(modelcall.CompletionRequest) string {
						return "[repair-note: " + token + "]\n" + repairedBody
					},
				},
				{
					text: func(modelcall.CompletionRequest) string {
						return "Closeout after boot2 pending repair [notes.txt:2]."
					},
				},
			}}
			h2 := BuildForTestAt(t, stateDir, WithLLMClient(script))
			AttachDefaultAmbient(t, h2, t.Context(), sessionID)
			pending, err := h2.Store.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(t.Context(), sessionID)
			testutil.FailErr(t, "get pending after reopen", err)
			if pending == nil || pending.Token != token {
				t.Fatalf("pending repair did not survive SQLite close+reopen: got %+v want token %q", pending, token)
			}

			_, err = h2.Sessions.Manager.Submissions.HostTurnWithAdmission(
				t.Context(), sessionID, store.PromptSubmissionOriginGroundingRetry,
				promptinput.Input{
					Text: surface.HostLoopWakeSentinel,
					HostSignal: &promptinput.HostSignal{
						Kind: wire.MessageKindHostLoopWake,
						ID:   string(anchor.LoopWake),
					},
				}, nil,
			)
			testutil.FailErr(t, "HostTurn same intent for pending repair", err)

			rec, err := h2.Store.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(t.Context(), sessionID, token)
			testutil.FailErr(t, "load published repair", err)
			if rec == nil || rec.Status != "published" || rec.PublishedNoteID == "" {
				t.Fatalf("A8 boot2 pending retry via resumed coordinator failed to publish: %+v", rec)
			}
			msgs, err := h2.Store.Transcript.GetMessages(t.Context(), sessionID)
			testutil.FailErr(t, "get messages boot2", err)
			if notes := countAgentNotes(msgs); notes != 1 {
				t.Fatalf("A8 boot2 published notes = %d, want 1", notes)
			}
			raw, err := os.ReadFile(execCounter)
			testutil.FailErr(t, "read execCounter boot2", err)
			if lines := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); lines != 1 {
				t.Fatalf("A8 boot2 executions = %d, want 1", lines)
			}
			dbApprovals, dbCheckpoints, dbLeases := vr04HostCounts(t, h2, sessionID)
			if dbApprovals != 0 || dbCheckpoints != 0 || dbLeases != 0 {
				t.Fatalf("A8 boot2 unexpected host counts: approvals=%d checkpoints=%d leases=%d", dbApprovals, dbCheckpoints, dbLeases)
			}
			t.Logf("A8 boot2 pending retry via resumed coordinator: receipts=1 executions=1 db_approvals=%d publications=1 db_leases=%d", dbApprovals, dbLeases)
		})

		// Evict ALL live evidence records directly from closed SQLite before Boot 3!
		t.Run("evict_evidence_records_before_boot3", func(t *testing.T) {
			rawDB := testdbfixture.OpenPath(t, filepath.Join(stateDir, "wiring-test.db"))
			_, err := rawDB.ExecContext(t.Context(), `DELETE FROM evidence_records WHERE session_id = ?`, sessionID)
			testutil.FailErr(t, "evict evidence_records", err)
		})

		// Boot 3: Reopen SQLite AFTER evidence eviction, reconstruct coordinator, and
		// ACTUALLY replay the ACCEPTED same-intent [repair-note: <token>] via LoopWake!
		t.Run("boot3_reopen_after_eviction_and_replay_accepted_retry_same_intent", func(t *testing.T) {
			script := &vr04ScriptLLM{steps: []vr04Step{
				{
					text: func(modelcall.CompletionRequest) string {
						return "[repair-note: " + token + "]\n" + repairedBody
					},
				},
				{
					text: func(modelcall.CompletionRequest) string {
						return "Done after duplicate accepted replay."
					},
				},
			}}
			h3 := BuildForTestAt(t, stateDir, WithLLMClient(script))
			AttachDefaultAmbient(t, h3, t.Context(), sessionID)

			_, err := h3.Sessions.Manager.Submissions.HostTurnWithAdmission(
				t.Context(), sessionID, store.PromptSubmissionOriginGroundingRetry,
				promptinput.Input{
					Text: surface.HostLoopWakeSentinel,
					HostSignal: &promptinput.HostSignal{
						Kind: wire.MessageKindHostLoopWake,
						ID:   string(anchor.LoopWake),
					},
				}, nil,
			)
			testutil.FailErr(t, "HostTurn same intent for accepted duplicate replay after eviction", err)

			rec, err := h3.Store.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(t.Context(), sessionID, token)
			testutil.FailErr(t, "load repair by token after reopen+eviction", err)
			if rec == nil || rec.Status != "published" || rec.PublishedNoteID == "" {
				t.Fatalf("A8 accepted repair did not survive SQLite close+reopen+eviction: %+v", rec)
			}
			wantDigest := guidance.NormalizeMidTurnNoteRepairBodyDigest(repairedBody)
			if rec.AcceptedBodySHA256 != wantDigest {
				t.Fatalf("A8 accepted_body_sha256 = %q, want %q", rec.AcceptedBodySHA256, wantDigest)
			}
			raw, err := os.ReadFile(execCounter)
			testutil.FailErr(t, "read execCounter boot3", err)
			if lines := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); lines != 1 {
				t.Fatalf("A8 boot3 executions after accepted replay = %d, want 1", lines)
			}
			msgs, err := h3.Store.Transcript.GetMessages(t.Context(), sessionID)
			testutil.FailErr(t, "get messages boot3", err)
			if notes := countAgentNotes(msgs); notes != 1 {
				t.Fatalf("A8 boot3 published notes after accepted replay = %d, want 1", notes)
			}
			if cmds := countToolResultsByName(msgs, "command"); cmds != 2 {
				t.Fatalf("A8 boot3 command receipts = %d, want 2 (1 setup + 1 op)", cmds)
			}
			dbApprovals, dbCheckpoints, dbLeases := vr04HostCounts(t, h3, sessionID)
			if dbApprovals != 0 || dbCheckpoints != 0 || dbLeases != 0 {
				t.Fatalf("A8 boot3 unexpected host counts: approvals=%d checkpoints=%d leases=%d", dbApprovals, dbCheckpoints, dbLeases)
			}
			t.Logf("A8 boot3 accepted replay after SQLite reopen+eviction: receipts=1 executions=1 db_approvals=%d publications=1 db_leases=%d accepted_sha=%s", dbApprovals, dbLeases, rec.AcceptedBodySHA256[:12])
		})

		// Different user intent after restart must NOT inherit a pending repair.
		t.Run("different_intent_retires_pending_without_inheriting", func(t *testing.T) {
			diffDir := t.TempDir()
			CleanupBundledRuntime(t, filepath.Join(diffDir, "config"))
			var diffSessID, diffTok string
			t.Run("create_pending", func(t *testing.T) {
				script := &vr04ScriptLLM{steps: []vr04Step{
					{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
						return []wire.ToolCall{{ID: "di-read", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
					}},
					{
						text: func(modelcall.CompletionRequest) string { return "Uncited update." },
						calls: func(modelcall.CompletionRequest) []wire.ToolCall {
							return []wire.ToolCall{{ID: "di-cmd", Name: "command", Args: map[string]any{"command": "echo hi"}}}
						},
					},
					{text: func(req modelcall.CompletionRequest) string { diffTok = extractRepairToken(req); return "" }},
				}}
				h1 := BuildForTestAt(t, diffDir, WithLLMClient(&vr04InterruptAfterTokenLLM{inner: script, tokenOut: &diffTok, interruptOnStep: 2}))
				sess, err := h1.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
				testutil.FailErr(t, "create session", err)
				diffSessID = sess.ID
				AttachDefaultAmbient(t, h1, t.Context(), sess.ID)
				_, _ = h1.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "First intent.")
			})
			t.Run("new_intent_after_reopen", func(t *testing.T) {
				script := &vr04ScriptLLM{steps: []vr04Step{
					{text: func(modelcall.CompletionRequest) string { return "[repair-note: " + diffTok + "]\n" + repairedBody }},
					{text: func(modelcall.CompletionRequest) string { return "Second intent closeout." }},
				}}
				h2 := BuildForTestAt(t, diffDir, WithLLMClient(script))
				AttachDefaultAmbient(t, h2, t.Context(), diffSessID)
				_, err := h2.Sessions.Manager.Submissions.Prompt(t.Context(), diffSessID, "Different user intent after restart.")
				testutil.FailErr(t, "prompt different intent", err)
				pendingAfter, err := h2.Store.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(t.Context(), diffSessID)
				testutil.FailErr(t, "pending after different intent", err)
				if pendingAfter != nil {
					t.Fatalf("A8 different intent must retire prior pending repair, got %+v", pendingAfter)
				}
				msgs, err := h2.Store.Transcript.GetMessages(t.Context(), diffSessID)
				testutil.FailErr(t, "get messages", err)
				if notes := countAgentNotes(msgs); notes != 0 {
					t.Fatalf("A8 different intent must not inherit/publish prior repair, notes=%d", notes)
				}
			})
		})
	})

	t.Run("legacy_rows_without_objective_bindings_infer_no_pass", func(t *testing.T) {
		h := BuildForTest(t)
		projDir := t.TempDir()
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		// Plain checklist row with no verification objective binding.
		h.SeedProgress(t, t.Context(), sess.ID)
		summary := h.Sessions.Manager.Verification.VerificationSummary(t.Context(), sess, nil)
		if summary != nil && summary.RequestedCheck != nil && summary.RequestedCheck.Decision == "verified" {
			t.Fatalf("A8 legacy rows without objective bindings must never infer verified: %+v", summary)
		}
	})
}

type vr04InterruptAfterTokenLLM struct {
	inner           *vr04ScriptLLM
	tokenOut        *string
	interruptOnStep int
	calls           atomic.Int32
}

func (m *vr04InterruptAfterTokenLLM) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	step := int(m.calls.Add(1)) - 1
	if step == m.interruptOnStep {
		if m.tokenOut != nil {
			*m.tokenOut = extractRepairToken(req)
		}
		return nil, fmt.Errorf("simulated transient provider disconnect")
	}
	return m.inner.Complete(ctx, req)
}

func (m *vr04InterruptAfterTokenLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true, ProviderID: "mock", Model: req.Model}
	close(ch)
	return ch, nil
}

// A9 · Optional correction:
// Continue with legitimate new work (retires pending); mixed payload performs
// neither action; invalid citation stays unpublished; intentional new
// invocation remains possible.
func TestVR04_A9_OptionalCorrectionAndMixedPayload(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")

	t.Run("continue_with_new_work_without_mandatory_repair", func(t *testing.T) {
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("one\ntwo\n"), 0o644))
		script := &vr04ScriptLLM{steps: []vr04Step{
			{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "a9-r1", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
			}},
			{
				text: func(modelcall.CompletionRequest) string { return "Uncited note." },
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a9-c1", Name: "command", Args: map[string]any{"command": "echo first"}}}
				},
			},
			{
				// Choose to continue directly with legitimate new work (no repair turn).
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a9-c2", Name: "command", Args: map[string]any{"command": "echo second"}}}
				},
			},
			{text: func(modelcall.CompletionRequest) string { return "Finished [notes.txt:1]." }},
		}}
		h := BuildForTest(t, WithLLMClient(script))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)
		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Run two commands.")
		testutil.FailErr(t, "prompt", err)

		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		if countToolResultsByName(msgs, "command") != 3 {
			t.Fatalf("A9 expected setup + both commands to execute, got %d", countToolResultsByName(msgs, "command"))
		}
		if countAgentNotes(msgs) != 0 {
			t.Fatalf("A9 uncited note must remain unpublished, got %d", countAgentNotes(msgs))
		}
	})

	t.Run("mixed_payload_performs_neither_and_invalid_citation_stays_unpublished", func(t *testing.T) {
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("one\ntwo\n"), 0o644))
		blockedMarker := filepath.Join(projDir, "must-not-exist.txt")

		var tok string
		script := &vr04ScriptLLM{steps: []vr04Step{
			{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "a9m-r1", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
			}},
			{
				text: func(modelcall.CompletionRequest) string { return "Uncited note." },
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a9m-c1", Name: "command", Args: map[string]any{"command": "echo initial"}}}
				},
			},
			{
				// Mixed payload: repair header + operational tool call -> must perform NEITHER.
				text: func(req modelcall.CompletionRequest) string {
					tok = extractRepairToken(req)
					return "[repair-note: " + tok + "]\nMixed note [notes.txt:1]."
				},
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a9m-blocked", Name: "command", Args: map[string]any{"command": fmt.Sprintf("echo bad > %q", blockedMarker)}}}
				},
			},
			{
				// Invalid citation in repair -> stays unpublished.
				text: func(modelcall.CompletionRequest) string {
					return "[repair-note: " + tok + "]\nBroken citation [nonexistent.go:999]."
				},
			},
			{
				// Intentional new invocation afterward remains possible.
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a9m-after", Name: "command", Args: map[string]any{"command": "echo intentional-new"}}}
				},
			},
			{text: func(modelcall.CompletionRequest) string { return "Done [notes.txt:2]." }},
		}}
		h := BuildForTest(t, WithLLMClient(script))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)
		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Exercise mixed and invalid repair.")
		testutil.FailErr(t, "prompt", err)

		if _, err := os.Stat(blockedMarker); !os.IsNotExist(err) {
			t.Fatalf("A9 mixed payload must not execute accompanying tool call")
		}
		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		if notes := countAgentNotes(msgs); notes != 0 {
			t.Fatalf("A9 mixed and invalid repairs must publish 0 notes, got %d", notes)
		}
		if cmds := countToolResultsByName(msgs, "command"); cmds != 3 {
			t.Fatalf("A9 expected setup + initial + intentional-new = 3 commands, got %d", cmds)
		}
	})
}

// A11 · Side effects & waits:
// File mutation occurs once across repair; wait whose narration fails visibility
// before admission (WAIT_HIDDEN_TEXT) creates 0 leases; accepted wait creates 1
// lease with selected conditions; repair after parking creates 0 second leases.
func TestVR04_A11_SideEffectsAndWaitLeases(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")

	t.Run("file_mutation_occurs_once_across_repair", func(t *testing.T) {
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("seed\n"), 0o644))
		mutFile := filepath.Join(projDir, "mutated.log")
		vr04WriteScript(t, projDir, "mutate.sh", fmt.Sprintf("#!/bin/sh\necho mutated >> %q\nexit 0\n", mutFile))

		script := &vr04ScriptLLM{steps: []vr04Step{
			{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "a11-r", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
			}},
			{
				text: func(modelcall.CompletionRequest) string { return "Applying mutation." },
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a11-mut", Name: "command", Args: map[string]any{"command": "sh mutate.sh"}}}
				},
			},
			{
				text: func(req modelcall.CompletionRequest) string {
					tok := extractRepairToken(req)
					return "[repair-note: " + tok + "]\nApplying mutation [notes.txt:1]."
				},
			},
			{text: func(modelcall.CompletionRequest) string { return "Complete [notes.txt:1]." }},
		}}
		h := BuildForTest(t, WithLLMClient(script))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)
		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Mutate file and update.")
		testutil.FailErr(t, "prompt", err)

		raw, err := os.ReadFile(mutFile)
		testutil.FailErr(t, "read mutFile", err)
		if lines := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); lines != 1 {
			t.Fatalf("A11 file mutation must occur exactly once, got %d lines", lines)
		}
		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		if countAgentNotes(msgs) != 1 {
			t.Fatalf("A11 expected 1 published note, got %d", countAgentNotes(msgs))
		}
	})

	t.Run("wait_hidden_text_refuses_with_zero_leases_then_accepted_wait_creates_one", func(t *testing.T) {
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("line1\nline2\n"), 0o644))
		releaseGate := filepath.Join(projDir, "release.gate")
		vr04WriteScript(t, projDir, "gated_job.sh", fmt.Sprintf("#!/bin/sh\nwhile [ ! -f %q ]; do sleep 0.05; done\necho done\nexit 0\n", releaseGate))

		var h *Harness
		var sess *wire.Session
		var bgHandle, watchHandle string
		var waitKind, waitTarget string
		var leasesAfterRefusal int
		var parkedLeaseCount int
		var parkedConditions string
		var parkedOwnerCallID string
		watchCtx, watchCancel := context.WithCancel(t.Context())
		defer watchCancel()
		watcherDone := make(chan struct{})
		var watcherStarted atomic.Bool

		extractWaitTarget := func(req modelcall.CompletionRequest) {
			bgHandle = extractJSONHandle(req)
			watchHandle = extractWatchHandle(req)
			if watchHandle != "" {
				waitKind, waitTarget = "watch_match", watchHandle
			} else {
				waitKind, waitTarget = "process_done", bgHandle
			}
		}

		script := &vr04ScriptLLM{steps: []vr04Step{
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a11w-read", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
				},
			},
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "a11w-bg", Name: "command", Args: map[string]any{"command": `{ sh gated_job.sh; } & echo "pid=$!"`}}}
				},
			},
			{
				// Step 3: Submit valid wait whose narration fails visibility (WAIT_HIDDEN_TEXT) BEFORE admission -> 0 leases!
				text: func(modelcall.CompletionRequest) string { return "Uncited wait narration." },
				calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
					extractWaitTarget(req)
					return []wire.ToolCall{{
						ID:   "a11w-wait-refused",
						Name: "wait",
						Args: map[string]any{
							"until_complete": true,
							"conditions":     []any{map[string]any{"kind": waitKind, "handles": []any{waitTarget}}},
						},
					}}
				},
			},
			{
				// Step 4: Observe 0 leases after pre-admission refusal, then submit cited admitted wait.
				text: func(modelcall.CompletionRequest) string {
					_, _, leasesAfterRefusal = vr04HostCounts(t, h, sess.ID)
					return "Waiting on " + bgHandle + " after reading [notes.txt:1]."
				},
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					if watcherStarted.CompareAndSwap(false, true) {
						go func() {
							defer close(watcherDone)
							deadline := time.Now().Add(10 * time.Second)
							for time.Now().Before(deadline) {
								if watchCtx.Err() != nil {
									_ = os.WriteFile(releaseGate, []byte("go"), 0o644)
									return
								}
								var cnt int
								var cond, owner string
								err := h.DB.QueryRowContext(watchCtx, `
									SELECT COUNT(*), COALESCE(MAX(conditions_json), ''), COALESCE(MAX(tool_call_id), '')
									FROM wait_leases WHERE session_id = ? AND status = 'armed'`, sess.ID).Scan(&cnt, &cond, &owner)
								if err == nil && cnt > 0 {
									parkedLeaseCount = cnt
									parkedConditions = cond
									parkedOwnerCallID = owner
									_ = os.WriteFile(releaseGate, []byte("go"), 0o644)
									return
								}
								time.Sleep(25 * time.Millisecond)
							}
							_ = os.WriteFile(releaseGate, []byte("go"), 0o644)
						}()
					}
					return []wire.ToolCall{{
						ID:   "a11w-wait-admitted",
						Name: "wait",
						Args: map[string]any{
							"until_complete": true,
							"conditions":     []any{map[string]any{"kind": waitKind, "handles": []any{waitTarget}}},
						},
					}}
				},
			},
			{
				text: func(modelcall.CompletionRequest) string { return "Wait complete [notes.txt:2]." },
			},
		}}

		h = BuildForTest(t, WithLLMClient(script))
		var err error
		sess, err = h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)

		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Wait for gated background job.")
		watchCancel()
		if watcherStarted.Load() {
			<-watcherDone
		}
		testutil.FailErr(t, "prompt", err)

		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		refused := toolResults(msgs, "wait", wire.ToolResultOutcomeRejected)
		if len(refused) != 1 || !strings.Contains(refused[0].Content, "Code: WAIT_HIDDEN_TEXT") {
			t.Fatalf("A11 expected 1 WAIT_HIDDEN_TEXT refusal before admission, got %+v", refused)
		}
		if leasesAfterRefusal != 0 {
			t.Fatalf("A11 pre-admission refused wait created %d leases, want 0", leasesAfterRefusal)
		}
		if parkedLeaseCount != 1 || parkedOwnerCallID != "a11w-wait-admitted" || !strings.Contains(parkedConditions, waitTarget) {
			t.Fatalf("A11 parked wait lease mismatch: count=%d owner=%q conditions=%q want target %q", parkedLeaseCount, parkedOwnerCallID, parkedConditions, waitTarget)
		}
		dbApprovals, dbCheckpoints, totalLeases := vr04HostCounts(t, h, sess.ID)
		if totalLeases != 1 || dbApprovals != 0 || dbCheckpoints != 0 {
			t.Fatalf("A11 final durable SQLite counts unexpected: total_wait_leases=%d approvals=%d checkpoints=%d", totalLeases, dbApprovals, dbCheckpoints)
		}
		if notes := agentNotes(msgs); len(notes) != 1 {
			t.Fatalf("A11 expected 1 cited note, got %d", len(notes))
		}
		t.Logf("A11 wait lease verified: after_refusal=0 parked=1 (owner=%s conditions=%s) total_leases=%d db_approvals=%d db_checkpoints=%d",
			parkedOwnerCallID, parkedConditions, totalLeases, dbApprovals, dbCheckpoints)
	})
}

// Combined mixed-outcome (VR01+VR02) + mid-turn note repair (VR03) in one
// integrated flow, surviving SQLite close + reopen.
func TestVR04_CombinedMixedOutcomeAndMidTurnRepair(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := t.TempDir()
	vr04WriteScript(t, projDir, "full_gate.sh", "#!/bin/sh\necho 'lane-1 FAIL'\nexit 255\n")
	vr04WriteScript(t, projDir, "subset_gate.sh", "#!/bin/sh\necho 'subset 6 passed'\nexit 0\n")

	var sessionID string
	t.Run("integrated_run", func(t *testing.T) {
		var h *Harness
		script := &vr04ScriptLLM{steps: []vr04Step{
			vr04ProbeSourceStep("comb-probe"),
			vr04BindObjectiveStep("comb-prog", "Run full gate", "sh full_gate.sh", "full"),
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "comb-full",
						Name: "command",
						Args: map[string]any{"command": "sh full_gate.sh", "verification": true, "objective_id": "p2"},
					}}
				},
			},
			{
				// Uncited note alongside subset verification run -> withheld with repair token!
				text: func(modelcall.CompletionRequest) string { return "Full gate failed; trying 2-file subset." },
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "comb-sub",
						Name: "command",
						Args: map[string]any{"command": "sh subset_gate.sh", "verification": true, "objective_id": "p2"},
					}}
				},
			},
			{
				// Citation-only repair publishes the mid-turn note WITHOUT replaying subset_gate.sh!
				// Must cite a pre-dispatch handle named in MID_TURN_NOTE_UNGROUNDED feedback.
				text: func(req modelcall.CompletionRequest) string {
					tok := extractRepairToken(req)
					var preHandle string
					for i := len(req.Messages) - 1; i >= 0; i-- {
						if strings.Contains(req.Messages[i].Content, "MID_TURN_NOTE_UNGROUNDED") {
							if m := observedHandlesRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 2 {
								preHandle = strings.TrimRight(m[1], ",.")
							}
							break
						}
					}
					return "[repair-note: " + tok + "]\nFull gate failed [" + preHandle + "]; trying 2-file subset."
				},
			},
			{
				text: func(req modelcall.CompletionRequest) string {
					handle := lastObservedHandle(req)
					return "Full gate failed (exit 255); 2-file subset passed [" + handle + "].\n[verify: blocked]"
				},
			},
		}}

		h = BuildForTestAt(t, stateDir, WithLLMClient(script))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		sessionID = sess.ID
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)

		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Run full gate and subset.")
		testutil.FailErr(t, "prompt", err)

		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		if cmds := countToolResultsByName(msgs, "command"); cmds != 2 {
			t.Fatalf("combined flow: expected exactly 2 command receipts (no replay), got %d", cmds)
		}
		if notes := countAgentNotes(msgs); notes != 1 {
			t.Fatalf("combined flow: expected 1 published repaired note, got %d", notes)
		}
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
			t.Fatalf("combined flow: closeout missing VerificationSummary")
		}
		if closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
			t.Fatalf("combined flow: headline must remain failed, got %+v", closeout.CompletionReport.VerificationSummary.RequestedCheck)
		}
	})

	t.Run("reload_after_reopen", func(t *testing.T) {
		h2 := BuildForTestAt(t, stateDir)
		msgs, err := h2.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "reload messages", err)
		if countAgentNotes(msgs) != 1 {
			t.Fatalf("combined reload: expected 1 published note")
		}
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil ||
			closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
			t.Fatalf("combined reload: VerificationSummary did not survive reload")
		}
	})
}

// Bounded evidence window usability (64 handles / 32 presentables):
// Seeds > 64 evidence handles in a session, triggers MID_TURN_NOTE_UNGROUNDED,
// and verifies the feedback examples remain usable and ground the repair!
func TestVR04_BoundedEvidenceWindowFeedbackUsability(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	testutil.FailErr(t, "seed target.txt", os.WriteFile(filepath.Join(projDir, "target.txt"), []byte("bounded-evidence-ok\n"), 0o644))

	var feedbackMsg string
	var chosenHandle string

	script := &vr04ScriptLLM{steps: []vr04Step{
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "bw-read", Name: "command", Args: map[string]any{"command": "cat -n target.txt"}}}
			},
		},
		{
			text: func(modelcall.CompletionRequest) string { return "Uncited note under large evidence ledger." },
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "bw-cmd", Name: "command", Args: map[string]any{"command": "echo check"}}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				tok := extractRepairToken(req)
				for i := len(req.Messages) - 1; i >= 0; i-- {
					if strings.Contains(req.Messages[i].Content, "MID_TURN_NOTE_UNGROUNDED") {
						feedbackMsg = req.Messages[i].Content
						if m := observedHandlesRE.FindStringSubmatch(feedbackMsg); len(m) == 2 {
							chosenHandle = strings.TrimRight(m[1], ",.")
						}
						break
					}
				}
				return "[repair-note: " + tok + "]\nUncited note under large evidence ledger [" + chosenHandle + "]."
			},
		},
		{
			text: func(modelcall.CompletionRequest) string {
				return "Done [target.txt:1]."
			},
		},
	}}

	h := BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	// Pre-seed 70 program evidence records (> 64 handle bound, > 32 presentables)
	// in the evidence ledger so the bounded window is exercised.
	status := 0
	for i := 1; i <= 70; i++ {
		inv := &wire.InvocationReceipt{ID: "seed-inv-" + strconv.Itoa(i), Tool: "command", ToolCallID: "seed-call-" + strconv.Itoa(i), Invoked: true}
		rcpt := &wire.CommandProgramReceipt{ID: "seed-prog-" + strconv.Itoa(i), ParentReceiptID: inv.ID, State: "completed", StatusCode: &status}
		_, err := h.Store.Evidence.CommitProgramObservation(t.Context(), sess.ID, "command", rcpt, fmt.Sprintf(`{"program_id":"%s","stdout":"seed-%d"}`, rcpt.ID, i))
		testutil.FailErr(t, "seed evidence "+strconv.Itoa(i), err)
	}

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Check target under large evidence ledger.")
	testutil.FailErr(t, "prompt", err)

	if feedbackMsg == "" || chosenHandle == "" {
		t.Fatalf("expected MID_TURN_NOTE_UNGROUNDED feedback with usable handle sample, got msg=%q handle=%q", feedbackMsg, chosenHandle)
	}
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	if notes := countAgentNotes(msgs); notes != 1 {
		t.Fatalf("bounded evidence window: feedback example handle %q failed to ground repair (notes=%d)", chosenHandle, notes)
	}
	t.Logf("Bounded evidence window verified (>70 seeded handles): feedback sample handle=%q grounded repair cleanly", chosenHandle)
}
