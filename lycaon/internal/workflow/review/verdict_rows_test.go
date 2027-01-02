package review_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/workflowrowstest"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// planReview is a plan run in its review phase.
func planReview(t *testing.T) (*workflow.RunManager, *api.WorkflowRun, *workflowrowstest.Writer) {
	t.Helper()
	mgr, blueprints, database := receiptManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := walkPlanRunToReview(t.Context(), t, mgr, blueprints, "sess-1")
	return mgr, run, workflowrowstest.New(t, database, mgr)
}

// requireRound checks the run's phase, and the review's rounds while it is in it.
func requireRound(t *testing.T, mgr *workflow.RunManager, run *api.WorkflowRun, phase string, attempt int) {
	t.Helper()
	after, err := mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read run", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read variables", err)
	if got := runstate.ReviewLoopAttempt(vars, run.CurrentPhase); after.CurrentPhase != phase || phase == run.CurrentPhase && got != attempt {
		t.Fatalf("phase = %s, attempt = %d, want %s and %d", after.CurrentPhase, got, phase, attempt)
	}
}

func TestAVerdictRowSettlesTheReviewOrAsksForAnotherRound(t *testing.T) {
	for _, tc := range []struct{ decision, outcome, phase string }{
		{"APPROVED", "accepted", "approve"},
		{"NEEDS_REVISION", "continues", "review"},
	} {
		t.Run(tc.decision, func(t *testing.T) {
			mgr, run, rows := planReview(t)
			given, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, map[string]any{
				"verdict": map[string]any{"verdict": tc.decision, "bullets": "scope matches the goal"},
			})
			testutil.FailErr(t, "give verdict", err)
			if given[0].Outcome != tc.outcome {
				t.Fatalf("result = %+v, want %s", given[0], tc.outcome)
			}
			requireRound(t, mgr, run, tc.phase, 1)
		})
	}
}

// The round after the last allowed one is refused, and it is not counted.
func TestVerdictRowsEndAtTheIterationCap(t *testing.T) {
	mgr, run, rows := planReview(t)
	again := map[string]any{"verdict": map[string]any{"verdict": "NEEDS_REVISION", "bullets": "verify section is missing"}}
	for round := 1; round <= 3; round++ {
		_, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, again)
		testutil.FailErr(t, "give verdict", err)
		requireRound(t, mgr, run, "review", round)
	}
	_, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, again)
	reject := workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictIterationCap)
	allowed, _ := reject.ReviewDetails.Value("paintedwolf.review_iteration_cap")
	if reject.Data["attempt"] != 3 || allowed != 3 {
		t.Fatalf("refusal = %+v, cap = %v", reject.Data, allowed)
	}
	requireRound(t, mgr, run, "review", 3)
}

func TestAVerdictRowNeedsAReviewPhase(t *testing.T) {
	mgr, _, database := receiptManager(t)
	rows := workflowrowstest.New(t, database, mgr)
	verdict := map[string]any{"verdict": map[string]any{"verdict": "APPROVED", "bullets": "x"}}
	_, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, verdict)
	workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictUnavailable)
	_, err = startRun(t.Context(), mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "start run", err)
	_, err = rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, verdict)
	workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictUnavailable)
}

func TestAMalformedVerdictRowNamesItsFaultAndIsNoRound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict map[string]any
		cited   []any
		reason  string
	}{
		{"unknown decision", map[string]any{"verdict": "SHIP_IT"}, nil, ""},
		{"misplaced citations", map[string]any{
			"verdict": "APPROVED", "bullets": "looks good",
			"cited_evidence": []any{map[string]any{"handle": "reviewer:read#1"}},
		}, nil, "cited_evidence"},
		{"a line without its file", map[string]any{"verdict": "APPROVED", "bullets": "looks good"}, []any{
			map[string]any{"path": "src/a.go", "line": 3}, map[string]any{"line": 7},
		}, "cited_evidence[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, run, rows := planReview(t)
			_, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, map[string]any{"verdict": tc.verdict, "cited_evidence": tc.cited})
			reject := workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictInvalid)
			expected, _ := reject.Data["expected_call"].(string)
			reason, _ := reject.Data["reason"].(string)
			if !strings.Contains(expected, "APPROVED|NEEDS_REVISION") || !strings.Contains(reason, tc.reason) {
				t.Fatalf("refusal = %+v", reject.Data)
			}
			requireRound(t, mgr, run, "review", 0)
		})
	}
}

// A refused verdict stays open. One statement repairs the part that was wrong,
// and the parts it leaves alone are those of the refused row.
func TestARefusedVerdictIsRepairedInPart(t *testing.T) {
	mgr, run, rows := planReview(t)
	mgr.Verdicts.VerdictGrounding = func(_ context.Context, _ string, cited []api.CitationGroundingCitedEvidence, _, _ []string) (guidance.VerdictGroundingEval, error) {
		if len(cited) == 0 {
			return guidance.VerdictGroundingEval{Code: policycode.SubmitVerdictCitationsRequired, ObservedHandles: []string{"reviewer-1:read#1"}}, nil
		}
		return guidance.VerdictGroundingEval{}, nil
	}
	refused := map[string]any{"verdict": map[string]any{"verdict": "APPROVED", "bullets": "scope matches the goal"}}
	_, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, refused)
	reject := workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictCitationsRequired)
	open, _ := reject.Data["open_verdict"].(string)
	if open == "" {
		t.Fatalf("the refusal names no open verdict: %+v", reject.Data)
	}
	requireRound(t, mgr, run, "review", 0)

	refused["id"] = open
	cited := map[string]any{"cited_evidence": []any{map[string]any{"handle": "reviewer-1:read#1"}}}
	given, err := rows.Update(t.Context(), "sess-1", runrows.RepairVerdict, refused, cited)
	testutil.FailErr(t, "repair verdict", err)
	if given[0].RowID != open || given[0].Outcome != "accepted" {
		t.Fatalf("result = %+v, want the open verdict accepted", given[0])
	}
	requireRound(t, mgr, run, "approve", 1)

	_, err = rows.Update(t.Context(), "sess-1", runrows.RepairVerdict, refused, cited)
	workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictUnavailable)
}

// A scan group that the verdict leaves out is named with its rule and its place,
// and accounting for it settles the review.
func TestAVerdictRowAccountsForTheInventory(t *testing.T) {
	mgr, blueprints, database := receiptManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startInventoryReviewOn(t, mgr)
	mgr.Coverage.Inventory = fakeInventory{run: []api.CodeScan{{
		ID: "scan", Status: api.CodeScanStatusComplete, ScannerID: "secrets", Findings: []api.SecurityFinding{secretFinding("src/a.go")},
	}}}
	rows := workflowrowstest.New(t, database, mgr)
	verdict := map[string]any{"verdict": "SELECTED", "claims": []any{}, "set_asides": []any{}}
	_, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, map[string]any{"verdict": verdict})
	reject := workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictInventoryUnaccounted)
	inventory, err := workflowreview.LoadRunInventory(t.Context(), mgr.Coverage.Inventory, run.ID)
	testutil.FailErr(t, "load groups", err)
	group := inventory.Groups[0].ID
	examples, _ := reject.Data["unaccounted_examples"].([]string)
	if !slices.ContainsFunc(examples, func(example string) bool {
		return strings.Contains(example, group) && strings.Contains(example, "src/a.go")
	}) {
		t.Fatalf("examples = %q, want group %s with its path", examples, group)
	}
	requireRound(t, mgr, run, "judge", 0)
	verdict["claims"] = []any{map[string]any{
		"id": "c1", "title": "Assessed", "statement": "Observed evidence", "status": "held", "scan_group_ids": []string{group},
	}}
	given, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, map[string]any{"verdict": verdict})
	testutil.FailErr(t, "give accounted verdict", err)
	if given[0].Outcome != "accepted" {
		t.Fatalf("result = %+v", given[0])
	}
}

// A verdict with separate mistakes is refused for one after the other.
// Each repair sends only its own part, and the last one settles the review.
func TestEachMistakeOfAVerdictIsRepairedAlone(t *testing.T) {
	mgr, blueprints, database := receiptManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startInventoryReviewOn(t, mgr)
	mgr.Coverage.Inventory = fakeInventory{run: []api.CodeScan{{
		ID: "scan", Status: api.CodeScanStatusComplete, ScannerID: "secrets", Findings: []api.SecurityFinding{secretFinding("src/a.go")},
	}}}
	const observed = "reviewer-1:read#1"
	mgr.Verdicts.VerdictGrounding = func(_ context.Context, _ string, cited []api.CitationGroundingCitedEvidence, _, _ []string) (guidance.VerdictGroundingEval, error) {
		for _, c := range cited {
			if c.Handle != observed {
				return guidance.VerdictGroundingEval{Code: policycode.SubmitVerdictCitationUngrounded, UngroundedCount: 1, UngroundedSample: []string{c.Handle}, ObservedHandles: []string{observed}}, nil
			}
		}
		return guidance.VerdictGroundingEval{}, nil
	}
	rows := workflowrowstest.New(t, database, mgr)
	claim := map[string]any{"id": "c1", "title": "Tokens stay local", "statement": "The reader's token is never sent", "status": "maybe", "scan_group_ids": []any{}}
	verdict := func(claims, setAsides []any) map[string]any {
		return map[string]any{"verdict": "SELECTED", "claims": claims, "set_asides": setAsides}
	}
	row := map[string]any{"verdict": verdict([]any{claim}, []any{}), "cited_evidence": []any{map[string]any{"handle": "reviewer-1:read#9"}}}
	_, err := rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, row)

	held := map[string]any{"id": "c1", "title": "Tokens stay local", "statement": "The reader's token is never sent", "status": "held", "scan_group_ids": []any{}}
	scanNamed := maps.Clone(held)
	scanNamed["scan_group_ids"] = []any{"scan"}
	aside := []any{map[string]any{"scanner": "lycaon-secrets", "paths": []any{"src/**"}, "reason": "The value is a sample"}}
	for _, step := range []struct {
		refused policycode.Code
		repair  map[string]any
	}{
		{policycode.SubmitVerdictInvalid, map[string]any{"verdict": verdict([]any{scanNamed}, []any{})}},
		{policycode.SubmitVerdictScanGroupUnknown, map[string]any{"verdict": verdict([]any{held}, []any{})}},
		{policycode.SubmitVerdictInventoryUnaccounted, map[string]any{"verdict": verdict([]any{held}, aside)}},
		{policycode.SubmitVerdictCitationUngrounded, map[string]any{"cited_evidence": []any{map[string]any{"handle": observed}}}},
	} {
		reject := workflowrowstest.RequireRefusal(t, err, step.refused)
		requireRound(t, mgr, run, "judge", 0)
		row["id"], _ = reject.Data["open_verdict"].(string)
		var given []recordcommits.RowResult
		given, err = rows.Update(t.Context(), "sess-1", runrows.RepairVerdict, row, step.repair)
		maps.Copy(row, step.repair)
		if err == nil && (len(given) != 1 || given[0].Outcome != "accepted") {
			t.Fatalf("result = %+v", given)
		}
	}
	testutil.FailErr(t, "repair the last mistake", err)
}
