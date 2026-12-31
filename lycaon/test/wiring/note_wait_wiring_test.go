package wiring

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func durableEffectCounts(t *testing.T, h *Harness, sessionID string) (approvals, checkpoints, leases int) {
	t.Helper()
	testutil.FailErr(t, "query approval_operations", h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM approval_operations WHERE session_id = ?`, sessionID).Scan(&approvals))
	testutil.FailErr(t, "query checkpoints", h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM checkpoints WHERE session_id = ?`, sessionID).Scan(&checkpoints))
	testutil.FailErr(t, "query wait_leases", h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM wait_leases WHERE session_id = ?`, sessionID).Scan(&leases))
	return approvals, checkpoints, leases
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

func TestUnpublishedTextRefusesAWaitBeforeItsLease(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")

	t.Run("wait_hidden_text_refuses_with_zero_leases_then_accepted_wait_creates_one", func(t *testing.T) {
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("line1\nline2\n"), 0o644))
		releaseGate := filepath.Join(projDir, "release.gate")
		writeFixtureScript(t, projDir, "gated_job.sh", fmt.Sprintf("#!/bin/sh\nwhile [ ! -f %q ]; do sleep 0.05; done\necho done\nexit 0\n", releaseGate))

		var h *Harness
		var sess *wire.Session
		var bgHandle, watchHandle string
		var waitKind, waitTarget string
		var leasesAfterRefusal int
		var parkedLeaseCount int
		var parkedConditions string
		var parkedOwnerCallID string

		extractWaitTarget := func(req modelcall.CompletionRequest) {
			bgHandle = extractJSONHandle(req)
			watchHandle = extractWatchHandle(req)
			if watchHandle != "" {
				waitKind, waitTarget = "watch_match", watchHandle
			} else {
				waitKind, waitTarget = "process_done", bgHandle
			}
		}

		script := &scriptedTurnLLM{steps: []scriptedTurnStep{
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "lease-read", Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}}}
				},
			},
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "lease-bg", Name: "command", Args: map[string]any{"command": `{ sh gated_job.sh; } & echo "pid=$!"`}}}
				},
			},
			{
				// Wait beside a citation that does not resolve is refused before admission (WAIT_HIDDEN_TEXT) and creates 0 leases.
				text: func(modelcall.CompletionRequest) string { return "Waiting after reading [notes.txt:900]." },
				calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
					extractWaitTarget(req)
					return []wire.ToolCall{{
						ID:   "lease-wait-refused",
						Name: "wait",
						Args: map[string]any{
							"until_complete": true,
							"conditions":     []any{map[string]any{"kind": waitKind, "handles": []any{waitTarget}}},
						},
					}}
				},
			},
			{
				// Record lease count after pre-admission refusal, then submit a cited wait.
				text: func(modelcall.CompletionRequest) string {
					_, _, leasesAfterRefusal = durableEffectCounts(t, h, sess.ID)
					return "Waiting on " + bgHandle + " after reading [notes.txt:1]."
				},
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "lease-wait-admitted",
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

		// The background job stays gated until the admitted wait's lease is
		// armed, so the recorded lease is the parked one, not a settled leftover.
		releaseJob := func() { _ = os.WriteFile(releaseGate, []byte("go"), 0o644) }
		t.Cleanup(releaseJob)
		parked := onWaitParked(t, h, sess, "lease-wait-admitted", func() {
			_ = h.DB.QueryRowContext(t.Context(), `
				SELECT COUNT(*), COALESCE(MAX(conditions_json), ''), COALESCE(MAX(tool_call_id), '')
				FROM wait_leases WHERE session_id = ? AND status = 'armed'`, sess.ID).Scan(&parkedLeaseCount, &parkedConditions, &parkedOwnerCallID)
			releaseJob()
		})

		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Wait for gated background job.")
		testutil.FailErr(t, "prompt", err)
		testutil.AwaitClosed(t, "the admitted wait parks", parked)
		WaitForSessionIdleGate(t, h, t.Context(), sess.ID)

		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		refused := toolResults(msgs, "wait", wire.ToolResultOutcomeRejected)
		if len(refused) != 1 || !strings.Contains(refused[0].Content, "Code: WAIT_HIDDEN_TEXT") {
			t.Fatalf("expected 1 WAIT_HIDDEN_TEXT refusal before admission, got %+v", refused)
		}
		if leasesAfterRefusal != 0 {
			t.Fatalf("pre-admission refused wait created %d leases, want 0", leasesAfterRefusal)
		}
		if parkedLeaseCount != 1 || parkedOwnerCallID != "lease-wait-admitted" || !strings.Contains(parkedConditions, waitTarget) {
			t.Fatalf("parked wait lease mismatch: count=%d owner=%q conditions=%q want target %q", parkedLeaseCount, parkedOwnerCallID, parkedConditions, waitTarget)
		}
		dbApprovals, dbCheckpoints, totalLeases := durableEffectCounts(t, h, sess.ID)
		if totalLeases != 1 || dbApprovals != 0 || dbCheckpoints != 0 {
			t.Fatalf("final durable SQLite counts unexpected: total_wait_leases=%d approvals=%d checkpoints=%d", totalLeases, dbApprovals, dbCheckpoints)
		}
		if notes := agentNotes(msgs); len(notes) != 1 {
			t.Fatalf("expected 1 cited note, got %d", len(notes))
		}
		t.Logf("wait lease verified: after_refusal=0 parked=1 (owner=%s conditions=%s) total_leases=%d db_approvals=%d db_checkpoints=%d",
			parkedOwnerCallID, parkedConditions, totalLeases, dbApprovals, dbCheckpoints)
	})
}

func TestMixedOutcomeAndAttachedNoteSurviveReload(t *testing.T) {
	t.Run("immediate shutdown", func(t *testing.T) { runMixedReportReload(t, false) })
	t.Run("drained", func(t *testing.T) { runMixedReportReload(t, true) })
}

func runMixedReportReload(t *testing.T, drain bool) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := t.TempDir()
	writeFixtureScript(t, projDir, "full_gate.sh", "#!/bin/sh\necho 'lane-1 FAIL'\nexit 255\n")
	writeFixtureScript(t, projDir, "subset_gate.sh", "#!/bin/sh\necho 'subset 6 passed'\nexit 0\n")

	const fullID, subsetID = "comb-full", "comb-sub"
	var sessionID, reportID string
	t.Run("integrated_run", func(t *testing.T) {
		var h *Harness
		script := &scriptedTurnLLM{steps: []scriptedTurnStep{
			probeSourceStep("comb-probe"),
			bindObjectiveStep("comb-prog", "Run full gate", "sh full_gate.sh", "full"),
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   fullID,
						Name: "command",
						Args: map[string]any{"command": "sh full_gate.sh | verify p2"},
					}}
				},
			},
			{
				// The host attaches the failed gate's receipt to this uncited note.
				text: func(modelcall.CompletionRequest) string { return "Full gate failed; trying 2-file subset." },
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   subsetID,
						Name: "command",
						Args: map[string]any{"command": "sh subset_gate.sh | verify p2"},
					}}
				},
			},
			{
				text: func(req modelcall.CompletionRequest) string {
					handle := lastObservedHandle(req)
					return "Full gate failed (exit 255); 2-file subset passed [" + handle + "].\n[verify: blocked - Full gate failed with exit 255]"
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

		if drain {
			requireFailedReportQuiescence(t, h, sess, script)
		}
		reportID = requireMixedDelivery(t, h, sess.ID, fullID, subsetID)
	})

	t.Run("reload_after_reopen", func(t *testing.T) {
		h := BuildForTestAt(t, stateDir)
		if got := requireMixedDelivery(t, h, sessionID, fullID, subsetID); got != reportID {
			t.Fatalf("reopened report = %s, want original %s", got, reportID)
		}
	})
}
