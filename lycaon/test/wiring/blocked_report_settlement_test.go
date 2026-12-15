package wiring

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func requireFailedReportQuiescence(t *testing.T, h *Harness, sess *api.Session, script *vr04ScriptLLM) {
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
	snap := vr04ProgressSnapshot(t, h, sess.ID)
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
	var reports, wakes int
	for _, msg := range msgs {
		switch msg.Kind {
		case api.MessageKindHostLoopWake:
			wakes++
		case api.MessageKindCompletionReport:
			reports++
			meta := msg.CompletionReport
			if msg.DraftStatus != api.DraftStatusCommitted || meta == nil || len(meta.Defects) > 0 || msg.Grounding == nil || !msg.Grounding.Traced {
				t.Error("expected an accepted grounded report")
				continue
			}
			if meta.SurfaceID != requestSurface || meta.Phase != run.CurrentPhase || msg.WorkflowRunID != run.ID {
				t.Errorf("report binding = %s/%s, want %s/%s on the active run", meta.SurfaceID, meta.Phase, requestSurface, run.CurrentPhase)
			}
			if meta.VerificationSummary == nil || meta.VerificationSummary.RequestedCheck == nil || meta.VerificationSummary.RequestedCheck.Decision != "failed" {
				t.Error("report did not preserve the failed verification")
			}
		}
	}
	t.Logf("workflow phase=%s batch=%s user calls=%d host calls=%d reports=%d wakes=%d", run.CurrentPhase, state.BatchPhase, userCalls, hostCalls, reports, wakes)
	if !surface.SurfaceDeliversReport(requestSurface) || userCalls != len(script.steps) || hostCalls != 0 || reports != 1 || wakes != 0 {
		t.Error("expected one final delivery without another turn for the unchanged failed objective")
	}
}

func requireMixedDelivery(t *testing.T, h *Harness, sessionID, fullID, subsetID string) string {
	t.Helper()
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "mixed verification transcript", err)
	var latest *api.Message
	var reports, wakes int
	commands := make(map[string]int)
	for i := range msgs {
		msg := &msgs[i]
		if msg.Role == api.MessageRoleAssistant && !api.IsAgentNoteMessage(*msg) {
			latest = msg
		}
		switch msg.Kind {
		case api.MessageKindCompletionReport:
			reports++
		case api.MessageKindHostLoopWake:
			wakes++
		}
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.Tool == "command" {
			commands[msg.ToolResult.ToolCallID]++
		}
	}
	if len(commands) != 2 || commands[fullID] != 1 || commands[subsetID] != 1 || countAgentNotes(msgs) != 1 {
		t.Fatalf("mixed verification commands=%v notes=%d", commands, countAgentNotes(msgs))
	}
	if reports != 1 || wakes != 0 || latest == nil || latest.ID == "" || latest.Kind != api.MessageKindCompletionReport ||
		latest.DraftStatus != api.DraftStatusCommitted || latest.CompletionReport == nil || len(latest.CompletionReport.Defects) != 0 {
		t.Fatalf("expected a single committed report without a successor, reports=%d wakes=%d", reports, wakes)
	}
	summary := latest.CompletionReport.VerificationSummary
	if summary == nil || summary.RequestedCheck == nil || summary.RequestedCheck.Decision != "failed" {
		t.Fatal("the reported verification must remain failed")
	}
	return latest.ID
}
