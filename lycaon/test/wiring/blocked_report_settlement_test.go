package wiring

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func requireFailedReportQuiescence(t *testing.T, h *Harness, sess *api.Session, script *scriptedTurnLLM) {
	t.Helper()
	ctx := t.Context()
	loop := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop()
	loop.Turns.WaitForAsyncTurns(ctx)
	current, err := h.Store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read delivered session", err)
	if current.Status != api.SessionStatusIdle {
		t.Errorf("session after delivery = %s, want idle", current.Status)
	} else {
		WaitForSessionIdleGate(t, h, ctx, sess.ID)
	}
	run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "ambient workflow", err)
	if run == nil || run.Status != api.WorkflowRunStatusRunning {
		t.Fatal("expected the ambient run to remain active")
	}
	state := h.Sessions.Manager.Workers.State.ForSession(ctx, current)
	if state.BatchPhase != batch.PhasePreDispatch {
		t.Errorf("failed verification moved batch to %s", state.BatchPhase)
	}
	snap := progressSnapshotFor(t, h, sess.ID)
	if !snap.HasOpenSteps() || len(snap.Rows) != 1 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
		t.Fatal("the failed verification objective must remain open")
	}

	var userCalls, hostCalls int
	var requestSurface string
	for _, req := range script.snapshotRequests() {
		if req.Composition != modelcall.CompositionConversation || req.Debug.SessionID != sess.ID {
			continue
		}
		if req.Debug.HostTurn {
			hostCalls++
		} else {
			userCalls++
			requestSurface = req.Debug.Surface
		}
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "settled transcript", err)
	report := requireSoleFailedReport(t, msgs)
	meta := report.CompletionReport
	if report.Grounding == nil || !report.Grounding.Traced {
		t.Error("expected grounded verification evidence")
	}
	if meta.SurfaceID != requestSurface || meta.Phase != run.CurrentPhase || report.WorkflowRunID != run.ID {
		t.Errorf("report binding = %s/%s, want %s/%s on the active run", meta.SurfaceID, meta.Phase, requestSurface, run.CurrentPhase)
	}
	t.Logf("workflow phase=%s batch=%s user calls=%d host calls=%d", run.CurrentPhase, state.BatchPhase, userCalls, hostCalls)
	if !surface.SurfaceDeliversReport(requestSurface) || userCalls != len(script.steps) || hostCalls != 0 {
		t.Error("expected one final delivery without another turn for the unchanged failed objective")
	}
}

func requireSoleFailedReport(t *testing.T, msgs []api.Message) *api.Message {
	t.Helper()
	var latest *api.Message
	var reports, wakes int
	for i := range msgs {
		msg := &msgs[i]
		if msg.Role == api.MessageRoleAssistant && !api.IsAgentNoteMessage(*msg) {
			latest = msg
		}
		if msg.Kind == api.MessageKindCompletionReport {
			reports++
		}
		if msg.Kind == api.MessageKindHostLoopWake {
			wakes++
		}
	}
	t.Logf("reports=%d wakes=%d", reports, wakes)
	if reports != 1 || wakes != 0 || latest == nil || latest.ID == "" || latest.Kind != api.MessageKindCompletionReport ||
		latest.DraftStatus != api.DraftStatusCommitted || latest.CompletionReport == nil || len(latest.CompletionReport.Defects) != 0 {
		t.Fatalf("expected a single committed report without a successor, reports=%d wakes=%d", reports, wakes)
	}
	summary := latest.CompletionReport.VerificationSummary
	if summary == nil || summary.RequestedCheck == nil || summary.RequestedCheck.Decision != "failed" {
		t.Fatal("the reported verification must remain failed")
	}
	return latest
}

func requireMixedDelivery(t *testing.T, h *Harness, sessionID, fullID, subsetID string) string {
	t.Helper()
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "mixed verification transcript", err)
	commands := make(map[string]int)
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.Tool == "command" {
			commands[msg.ToolResult.ToolCallID]++
		}
	}
	if len(commands) != 2 || commands[fullID] != 1 || commands[subsetID] != 1 || countAgentNotes(msgs) != 1 {
		t.Fatalf("mixed verification commands=%v notes=%d", commands, countAgentNotes(msgs))
	}
	return requireSoleFailedReport(t, msgs).ID
}
