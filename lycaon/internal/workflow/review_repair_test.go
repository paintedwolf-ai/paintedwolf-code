package workflow

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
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

// refuseVerdict records the i-th refused verdict of the run's review. Each
// belongs to a call of its own and has the same mistake when the field is equal.
func refuseVerdict(t *testing.T, mgr *RunManager, run *api.WorkflowRun, phase string, i int, field string) {
	t.Helper()
	_, err := mgr.Repairs.RecordRefused(t.Context(), workflowreview.RefusedVerdict{
		RunID: run.ID, Phase: phase, ResponseID: fmt.Sprintf("call-%d", i), AttemptID: fmt.Sprintf("row-%d", i),
		Submission: map[string]any{"verdict": map[string]any{"verdict": "CLAIMED"}},
		Feedback:   api.ToolFeedback{Code: policycode.SubmitVerdictInvalid.String(), Details: map[string]any{"field": field}},
	})
	testutil.FailErr(t, "record refused verdict", err)
}

func TestReviewRepairBlocksOnceAndResumeRetainsWork(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManager(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	for i := 0; i < 3; i++ {
		refuseVerdict(t, mgr, run, run.CurrentPhase, i, "verdict.coverage")
		refuseVerdict(t, mgr, run, run.CurrentPhase, i, "verdict.coverage")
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

func TestReviewRepairIgnoresResultsFromPriorPhase(t *testing.T) {
	mgr, _, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	refuseVerdict(t, mgr, run, "previous_phase", 0, "verdict.coverage")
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
		refuseVerdict(t, mgr, run, run.CurrentPhase, i, fmt.Sprintf("verdict.claims[%d]", i))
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
