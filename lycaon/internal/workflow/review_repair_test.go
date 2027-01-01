package workflow

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func startReviewLoopRun(ctx context.Context, t *testing.T, mgr *RunManager) *api.WorkflowRun {
	t.Helper()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"rltest@1.0.0": reviewLoopTestManifest()})
	run, err := startRun(ctx, mgr, "sess-1", "rltest", "1.0.0")
	testutil.FailErr(t, "startRun rltest", err)
	if run.CurrentPhase != "judge" {
		t.Fatalf("phase = %q want judge", run.CurrentPhase)
	}
	return run
}

func persistReviewResponse(t *testing.T, mgr *RunManager, session string, msg api.Message) {
	t.Helper()
	assistant := api.Message{ID: msg.ToolResult.AssistantMessageID, Role: api.MessageRoleAssistant, CreatedAt: time.Now().UTC(), ToolCalls: []api.ToolCall{{ID: msg.ToolResult.ToolCallID, Name: "submit_verdict"}}}
	msg.CreatedAt = assistant.CreatedAt.Add(time.Millisecond)
	msg.Role = api.MessageRoleTool
	testutil.FailErr(t, "persist review response", mgr.Transcript.TranscriptStore.AppendMessages(t.Context(), session, assistant, msg))
}

func TestReviewRepairBlocksOnceAndResumeRetainsWork(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManager(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	for i := 0; i < 3; i++ {
		msg := api.Message{ID: fmt.Sprintf("result-%d", i), WorkflowRunID: run.ID, ToolResult: &api.ToolResult{Tool: "submit_verdict", Outcome: api.ToolResultOutcomeRejected, AssistantMessageID: fmt.Sprintf("response-%d", i), ToolCallID: fmt.Sprintf("call-%d", i), Codes: []string{"TOOL_ARGS_INVALID"}, Feedback: []api.ToolFeedback{{Code: "TOOL_ARGS_INVALID", Details: map[string]any{"field": "verdict.coverage"}}}}}
		persistReviewResponse(t, mgr, run.SessionID, msg)
		testutil.FailErr(t, "record repair", mgr.Repairs.RecordReviewToolResult(t.Context(), run.SessionID, msg))
		testutil.FailErr(t, "replay repair", mgr.Repairs.RecordReviewToolResult(t.Context(), run.SessionID, msg))
	}
	got, err := mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "get run", err)
	if got.Status != api.WorkflowRunStatusPaused || got.PauseReason != runstate.ReviewBlockedReason {
		t.Fatalf("run did not pause: %+v", got)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read vars", err)
	repair, err := runstate.CurrentReviewRepair(vars, "judge")
	testutil.FailErr(t, "read repair", err)
	if repair == nil || len(repair.Responses) != 3 || repair.State != "blocked" {
		t.Fatalf("repair: %+v", repair)
	}
	pending, err := mgr.Policy.ActiveReviewVerdictPending(t.Context(), run.SessionID)
	testutil.FailErr(t, "read review verdict", err)
	if pending {
		t.Fatal("blocked review still demands a verdict")
	}
	if workflowgates.SatisfiedInVars(vars, "evidence_passed:rl_key") {
		t.Fatal("block passed evidence gate")
	}
	resumed, err := mgr.Controls.Resume(t.Context(), run.ID)
	testutil.FailErr(t, "resume", err)
	if resumed.CurrentPhase != "judge" || resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("resume changed work: %+v", resumed)
	}
}

func TestReviewContractBlocksWithoutModelAttempts(t *testing.T) {
	mgr, _, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	testutil.FailErr(t, "block impossible contract", mgr.Repairs.BlockContract(t.Context(), run.ID, fmt.Errorf("host id rejected by schema")))
	got, err := mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read blocked run", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read snapshot", err)
	repair, err := runstate.CurrentReviewRepair(vars, run.CurrentPhase)
	testutil.FailErr(t, "decode snapshot", err)
	if got.Status != api.WorkflowRunStatusPaused || repair == nil || repair.Snapshot == nil || len(repair.Responses) != 0 {
		t.Fatalf("contract not blocked atomically: run=%+v repair=%+v", got, repair)
	}
	if workflowgates.SatisfiedInVars(vars, "evidence_passed:rl_key") {
		t.Fatal("contract failure stamped a successful verdict")
	}
}

func TestReviewRepairRecoveryCountsResponsesOnce(t *testing.T) {
	mgr, _, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	for i := 0; i < 3; i++ {
		msg := api.Message{ID: fmt.Sprintf("durable-result-%d", i), Role: api.MessageRoleTool, WorkflowRunID: run.ID, CreatedAt: time.Now().UTC(), ToolResult: &api.ToolResult{Tool: "submit_verdict", ToolCallID: fmt.Sprintf("call-%d", i), AssistantMessageID: fmt.Sprintf("response-%d", i), Outcome: api.ToolResultOutcomeRejected, Codes: []string{"TOOL_ARGS_INVALID"}, Feedback: []api.ToolFeedback{{Code: "TOOL_ARGS_INVALID", Details: map[string]any{"workflow_phase": run.CurrentPhase, "field": "verdict.coverage"}}}}}
		persistReviewResponse(t, mgr, run.SessionID, msg)
	}
	testutil.FailErr(t, "recover response accounting", mgr.Repairs.Recover(t.Context()))
	testutil.FailErr(t, "repeat recovery", mgr.Repairs.Recover(t.Context()))
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read recovered episode", err)
	repair, err := runstate.CurrentReviewRepair(vars, run.CurrentPhase)
	testutil.FailErr(t, "decode recovered episode", err)
	if repair == nil || len(repair.Responses) != 3 || repair.State != "blocked" {
		t.Fatalf("recovery episode: %+v", repair)
	}
}

func TestReviewRepairIgnoresResultsFromPriorPhase(t *testing.T) {
	mgr, _, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	msg := api.Message{ID: "old-result", WorkflowRunID: run.ID, ToolResult: &api.ToolResult{Tool: "submit_verdict", ToolCallID: "old-call", Outcome: api.ToolResultOutcomeRejected, Codes: []string{"TOOL_ARGS_INVALID"}, Feedback: []api.ToolFeedback{{Code: "TOOL_ARGS_INVALID", Details: map[string]any{"workflow_phase": "previous_phase"}}}}}
	testutil.FailErr(t, "ignore old result", mgr.Repairs.RecordReviewToolResult(t.Context(), run.SessionID, msg))
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read current episode", err)
	repair, err := runstate.CurrentReviewRepair(vars, run.CurrentPhase)
	testutil.FailErr(t, "decode episode", err)
	if repair != nil {
		t.Fatal("prior phase refusal affected current repair budget")
	}
}

func TestAcceptedVerdictResolvesResumedBlockedEpisode(t *testing.T) {
	vars := map[string]any{runstate.ReviewRepairsKey: []runstate.ReviewRepair{{ID: "episode", Phase: "claims", State: "blocked", Snapshot: &runstate.ReviewSnapshot{Unavailable: []string{"worker ledger"}}}}}
	updated, err := runstate.ResolveReviewRepair(vars, "claims")
	testutil.FailErr(t, "resolve resumed episode", err)
	repair, err := runstate.CurrentReviewRepair(updated, "claims")
	testutil.FailErr(t, "read resolved episode", err)
	if repair == nil || repair.State != "resolved" || repair.Snapshot == nil {
		t.Fatalf("resolved repair lost historical snapshot: %+v", repair)
	}
}

func TestReviewRepairCountsOneResponseAndRetainsLatestCandidate(t *testing.T) {
	episode := runstate.ReviewRepair{}
	if !episode.ObserveResponse("r1", "first", "a") || !episode.ObserveResponse("r1", "second", "b") {
		t.Fatal("new results were not retained")
	}
	if len(episode.Responses) != 1 || episode.Repeated != 1 || episode.Fingerprint != "b" {
		t.Fatalf("same response counted twice: %+v", episode)
	}
	if episode.ObserveResponse("r1", "first", "a") || episode.Fingerprint != "b" {
		t.Fatal("replay replaced the newer diagnostic")
	}
	episode.ObserveResponse("r2", "third", "b")
	if episode.Repeated != 2 {
		t.Fatal("repetition did not follow the prior response's final defect")
	}
}

func TestReviewRepairTotalBudgetBoundsChangingDefects(t *testing.T) {
	mgr, _, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	for i := 0; i < 8; i++ {
		msg := api.Message{ID: fmt.Sprintf("result-%d", i), WorkflowRunID: run.ID, ToolResult: &api.ToolResult{Tool: "submit_verdict", ToolCallID: fmt.Sprintf("call-%d", i), AssistantMessageID: fmt.Sprintf("response-%d", i), Outcome: api.ToolResultOutcomeRejected, Codes: []string{"TOOL_ARGS_INVALID"}, Feedback: []api.ToolFeedback{{Code: "TOOL_ARGS_INVALID", Details: map[string]any{"field": fmt.Sprintf("verdict.claims[%d]", i)}}}}}
		persistReviewResponse(t, mgr, run.SessionID, msg)
		testutil.FailErr(t, "record changing defect", mgr.Repairs.RecordReviewToolResult(t.Context(), run.SessionID, msg))
		got, err := mgr.Store.Runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "read repair state", err)
		if i < 7 && got.Status != api.WorkflowRunStatusRunning {
			t.Fatalf("repair stopped early at %d", i+1)
		}
		if i == 7 && (got.Status != api.WorkflowRunStatusPaused || got.PauseReason != runstate.ReviewBlockedReason) {
			t.Fatal("changing defects exceeded the response allowance")
		}
	}
}

func TestReviewRepairFingerprintTracksAllRepairsAsASet(t *testing.T) {
	feedback := func(rows ...runstate.VerdictRepair) []api.ToolFeedback {
		return []api.ToolFeedback{{Code: policycode.SubmitVerdictInvalid.String(), Details: map[string]any{"repairs": rows}}}
	}
	first := runstate.VerdictRepair{Code: policycode.ToolArgsInvalid, Details: map[string]any{"field": "coverage"}}
	second := runstate.VerdictRepair{Code: policycode.ToolArgsInvalid, Details: map[string]any{"field": "claims"}}
	before := runstate.ReviewIssueFingerprint(feedback(first, second))
	if before != runstate.ReviewIssueFingerprint(feedback(second, first)) {
		t.Fatal("repair ordering changed defect identity")
	}
	if before == runstate.ReviewIssueFingerprint(feedback(first)) {
		t.Fatal("fixing a secondary repair did not change defect identity")
	}
}

type unavailableReviewLedger struct{ err error }

func (l unavailableReviewLedger) ListReviewLoopEvidence(context.Context, string, string, string) ([]evidence.Record, error) {
	return nil, l.err
}

func TestReviewVerdictsDoesNotTreatUnreadableLedgerAsEmpty(t *testing.T) {
	want := errors.New("ledger unavailable")
	manifest := workflowdef.Manifest{PhaseDefs: []workflowdef.PhaseDef{{ID: "claims", ReviewLoop: &workflowdef.ReviewLoopDef{}}}}
	_, err := workflowpresentation.ReviewVerdicts(t.Context(), unavailableReviewLedger{want}, &api.WorkflowRun{ID: "run", SessionID: "session"}, manifest)
	if !errors.Is(err, want) {
		t.Fatalf("ledger failure hidden: %v", err)
	}
}

func TestReviewRepairDoesNotInferSameDefectFromCodeOrProse(t *testing.T) {
	identity := runstate.ReviewIssueFingerprint([]api.ToolFeedback{{Code: policycode.SubmitVerdictInvalid.String(), Details: map[string]any{"reason": "invalid claim"}}})
	if identity != "" {
		t.Fatal("unstructured diagnostic treated as a proven repeated defect")
	}
	var episode runstate.ReviewRepair
	for i := 0; i < 3; i++ {
		episode.ObserveResponse(fmt.Sprint(i), fmt.Sprint(i), identity)
	}
	if episode.Repeated != 0 || len(episode.Responses) != 3 {
		t.Fatalf("unstructured errors charged the wrong budget: %+v", episode)
	}
}

func TestReviewRepairWaitsForWholeResponse(t *testing.T) {
	assistant := api.Message{ID: "response", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "first", Name: "submit_verdict"}, {ID: "second", Name: "submit_verdict"}}}
	first := api.Message{ID: "result-1", ToolResult: &api.ToolResult{Tool: "submit_verdict", AssistantMessageID: "response", ToolCallID: "first"}}
	second := api.Message{ID: "result-2", ToolResult: &api.ToolResult{Tool: "submit_verdict", AssistantMessageID: "response", ToolCallID: "second"}}
	ready, err := finalReviewResponseResult([]api.Message{assistant, first}, first)
	testutil.FailErr(t, "inspect unfinished response", err)
	if ready {
		t.Fatal("first rejection can interrupt the response's later correction")
	}
	history := []api.Message{assistant, first, second}
	ready, err = finalReviewResponseResult(history, first)
	testutil.FailErr(t, "replay earlier result", err)
	if ready {
		t.Fatal("recovery accounted the earlier candidate")
	}
	ready, err = finalReviewResponseResult(history, second)
	testutil.FailErr(t, "inspect settled response", err)
	if !ready {
		t.Fatal("final candidate was not admitted for repair accounting")
	}
}

// damagedTranscripts cannot read the messages of one chat.
type damagedTranscripts struct {
	reviewTranscript
	chat string
}

func (d damagedTranscripts) GetMessages(ctx context.Context, sessionID string) ([]api.Message, error) {
	if sessionID == d.chat {
		return nil, errors.New("damaged")
	}
	return d.reviewTranscript.GetMessages(ctx, sessionID)
}

func TestStartRepairsTheReviewsBesideADamagedOne(t *testing.T) {
	mgr, sessions, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	testdbseed.InsertWorkflowRun(t, sessions.DB(), "a-damaged-run", "a-damaged", testdbseed.DefaultProjectID)
	_, err := sessions.DB().ExecContext(t.Context(), "UPDATE workflow_runs SET created_at = '2000-01-01T00:00:00Z', updated_at = '2000-01-01T00:00:00Z' WHERE id = 'a-damaged-run'")
	testutil.FailErr(t, "list the damaged run first", err)
	msg := api.Message{ID: "result", WorkflowRunID: run.ID, ToolResult: &api.ToolResult{Tool: "submit_verdict", ToolCallID: "call", AssistantMessageID: "response", Outcome: api.ToolResultOutcomeRejected, Codes: []string{"TOOL_ARGS_INVALID"}, Feedback: []api.ToolFeedback{{Code: "TOOL_ARGS_INVALID", Details: map[string]any{"workflow_phase": run.CurrentPhase, "field": "verdict.coverage"}}}}}
	persistReviewResponse(t, mgr, run.SessionID, msg)
	mgr.Repairs.TranscriptStore = damagedTranscripts{mgr.Repairs.TranscriptStore, "a-damaged"}

	items, fault := bootrecovery.SplitItems(mgr.Repairs.Recover(t.Context()))
	if fault != nil || len(items) != 1 || items[0].ID != "a-damaged-run" {
		t.Fatalf("recovery reports %v and fault %v", items, fault)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read recovered run", err)
	repair, err := runstate.CurrentReviewRepair(vars, run.CurrentPhase)
	testutil.FailErr(t, "read repair", err)
	if repair == nil || len(repair.Responses) != 1 {
		t.Fatalf("the healthy review was not repaired: %+v", repair)
	}
}
