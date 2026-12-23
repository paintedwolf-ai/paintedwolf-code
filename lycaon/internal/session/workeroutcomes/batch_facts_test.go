package workeroutcomes_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

func batchWorkerSummary(jobID string, status api.WorkerSummaryStatus, report workercompletion.WorkerCompletionReport) *api.WorkerSummaryMeta {
	childSessionID := "child-" + jobID
	agentType := orchestration.ProfileImplementer
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:          jobID,
		ChildSessionID: childSessionID,
		AgentType:      agentType,
		State:          string(status),
		Report:         report,
	})
	return &api.WorkerSummaryMeta{
		WorkerID:       jobID,
		ChildSessionID: childSessionID,
		AgentType:      agentType,
		Status:         status,
		Envelope:       envelope,
	}
}

func idleBatchReadyState() surface.ImplementSessionState {
	return surface.ImplementSessionState{
		WorkersInFlight:   0,
		PendingOverlayIDs: []string{},
	}
}

func allTerminalProgress() progress.Snapshot {
	return progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "implement"},
		{ID: "p2", State: progress.ProgressStateDone, Label: "verify"},
	}}
}

func inlineEditHistory() []api.Message {
	return []api.Message{
		{Role: api.MessageRoleUser, Content: "fix the handler"},
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "c1", Name: "edit", Args: map[string]any{
				"path": "internal/handler.go",
			}}},
		},
		{
			Role:    api.MessageRoleTool,
			Content: "ok",
			ToolResult: &api.ToolResult{
				Outcome:   api.ToolResultOutcomeCompleted,
				FileEdits: []api.FileEditSnapshot{{Path: "internal/handler.go"}},
			},
		},
	}
}

func TestBatchReady_verifyNotRequiredAllowsWrapup(t *testing.T) {
	history := inlineEditHistory()
	state := idleBatchReadyState()
	if !workeroutcomes.BatchReadyForSynthesis(state, history, allTerminalProgress(), false, false) {
		t.Fatal("BatchReady must allow wrap-up when verify is not required")
	}
	if workeroutcomes.OpenRepairSinceUserIntent(history, false) {
		t.Fatal("OpenRepair must be false before verify runs")
	}
}

func TestBatchReady_explicitVerifyRequirementWithPass(t *testing.T) {
	history := inlineEditHistory()
	state := idleBatchReadyState()
	if !workeroutcomes.BatchReadyForSynthesis(state, history, allTerminalProgress(), true, true) {
		t.Fatal("BatchReady must be true when host verify passed")
	}
}

func TestOpenRepair_verifyFailed(t *testing.T) {
	history := inlineEditHistory()
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, history, allTerminalProgress(), true, false) {
		t.Fatal("BatchReady must be false when verify failed")
	}
	if !workeroutcomes.OpenRepairSinceUserIntent(history, true) {
		t.Fatal("OpenRepair must be true for failed host verify")
	}
}

func TestBatchReady_allTerminalPreVerifyInlineEdit(t *testing.T) {
	history := inlineEditHistory()
	state := idleBatchReadyState()
	snap := progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "implement"},
		{ID: "p2", State: progress.ProgressStatePending, Label: "verify"},
	}}
	if workeroutcomes.BatchReadyForSynthesis(state, history, snap, true, false) {
		t.Fatal("AllTerminal pre-verify with inline edit must block synthesis")
	}
}

func TestBatchReady_planMissingReadOnlyQA(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "what does this repo do?"},
		{Role: api.MessageRoleAssistant, Content: "It is a coding agent."},
	}
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, history, progress.Snapshot{}, false, false) {
		t.Fatal("BatchReady must be false without a terminal plan")
	}
}

func TestBatchReady_implementerTerminalWithExplicitVerifyRequirement(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "add feature"},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: batchWorkerSummary("j-impl", api.WorkerSummaryStatusComplete,
				workercompletion.WorkerCompletionReport{LegStatus: "complete", FilesModified: []string{"src/a.go"}}),
		},
	}
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, history, allTerminalProgress(), true, false) {
		t.Fatal("writer worker without host verify pass must block synthesis")
	}
}

func TestBatchReady_canceledLegDoesNotWedge(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "add feature"},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: batchWorkerSummary("j-cancel", api.WorkerSummaryStatusCanceled,
				workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: "canceled by coordinator"}),
		},
	}
	state := idleBatchReadyState()
	since := api.UserIntentBoundary(history)
	if workeroutcomes.OpenWorkerEnvelopeSince(history, since) {
		t.Fatal("canceled leg must not register as an open worker envelope")
	}
	if workeroutcomes.OpenRepairSinceUserIntent(history, false) {
		t.Fatal("canceled leg must not be flagged as open repair")
	}
	if !workeroutcomes.BatchReadyForSynthesis(state, history, allTerminalProgress(), false, false) {
		t.Fatal("canceled leg must not wedge BatchReadyForSynthesis")
	}
}

func TestBatchReady_failedLegFlagsRepairWithoutWedgingSynthesis(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "add feature"},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: batchWorkerSummary("j-fail", api.WorkerSummaryStatusFailed,
				workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: "provider rejected the request"}),
		},
	}
	state := idleBatchReadyState()
	since := api.UserIntentBoundary(history)
	if workeroutcomes.OpenWorkerEnvelopeSince(history, since) {
		t.Fatal("failed leg must not register as an open worker envelope")
	}
	if !workeroutcomes.OpenRepairSinceUserIntent(history, false) {
		t.Fatal("failed leg must be flagged as open repair")
	}
	if !workeroutcomes.BatchReadyForSynthesis(state, history, allTerminalProgress(), false, false) {
		t.Fatal("failed leg must not wedge BatchReadyForSynthesis")
	}
}

func TestOpenWorkerEnvelopeSince_blockingStates(t *testing.T) {
	for _, tc := range []struct {
		state      string
		wantRepair bool
	}{
		{state: "open"},
		{state: "needs_decision"},
		{state: "held"},
	} {
		state := tc.state
		status := api.WorkerSummaryStatus(state)
		history := []api.Message{
			{Role: api.MessageRoleUser, Content: "add feature"},
			{
				Role:          api.MessageRoleAssistant,
				WorkerSummary: batchWorkerSummary("j-"+state, status, workercompletion.WorkerCompletionReport{LegStatus: "partial"}),
			},
		}
		since := api.UserIntentBoundary(history)
		if !workeroutcomes.OpenWorkerEnvelopeSince(history, since) {
			t.Fatalf("state %q must register as an open worker envelope", state)
		}
		if got := workeroutcomes.OpenRepairSinceUserIntent(history, false); got != tc.wantRepair {
			t.Fatalf("state %q repair = %v want %v", state, got, tc.wantRepair)
		}
	}
}

func TestOpenWorkerEnvelopeSince_doesNotParseMessageContent(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "add feature"},
		{
			Role:    api.MessageRoleAssistant,
			Content: `<task job_id="j-open" child_session_id="child-j-open" agent_type="implementer" state="open"><summary>working</summary></task>`,
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID:       "j-open",
				ChildSessionID: "child-j-open",
				AgentType:      orchestration.ProfileImplementer,
				Status:         api.WorkerSummaryStatusOpen,
			},
		},
	}
	if workeroutcomes.OpenWorkerEnvelopeSince(history, api.UserIntentBoundary(history)) {
		t.Fatal("message content supplied the worker envelope")
	}
}

func TestOpenRepair_partialLegStatus(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "add feature"},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: batchWorkerSummary("j-partial", api.WorkerSummaryStatusPartial,
				workercompletion.WorkerCompletionReport{LegStatus: "partial"}),
		},
	}
	if !workeroutcomes.OpenRepairSinceUserIntent(history, false) {
		t.Fatal("partial leg_status must trigger open repair")
	}
}

func TestFinishedWorkerLegGatesRepairAndSynthesisUntilNextIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		leg           string
		repair, ready bool
	}{
		{"complete", false, true},
		{"partial", true, false},
		{"blocked", true, false},
		{"", false, true},
	} {
		history := []api.Message{
			{Role: api.MessageRoleUser, Content: "add feature"},
			{Role: api.MessageRoleAssistant, WorkerSummary: batchWorkerSummary("j-impl", api.WorkerSummaryStatusComplete, workercompletion.WorkerCompletionReport{LegStatus: tc.leg, Brief: "worker finished"})},
		}
		repair := workeroutcomes.OpenRepairSinceUserIntent(history, false)
		ready := workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), history, allTerminalProgress(), false, false)
		if repair != tc.repair || ready != tc.ready {
			t.Fatalf("finished worker leg %q: repair=%t ready=%t; want repair=%t ready=%t", tc.leg, repair, ready, tc.repair, tc.ready)
		}
		history = append(history, api.Message{Role: api.MessageRoleUser, Content: "start another feature"})
		if workeroutcomes.OpenRepairSinceUserIntent(history, false) {
			t.Fatalf("prior leg %q carried repair across user intent", tc.leg)
		}
	}
}
