package review_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workflowrowstest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAcceptedReviewReportRetainsItsSubject(t *testing.T) {
	mgr, run, manifest, database := reviewAssignmentDatabaseFixture(t)
	task := api.WorkerTask{ID: "review", WorkflowRunID: run.ID, WorkflowPhase: run.CurrentPhase, AgentType: "auditor"}
	bindReview(t, mgr, database, run, &task)
	binding, err := mgr.Assignments.TaskCoverageAssignment(t.Context(), &task)
	testutil.FailErr(t, "read assignment", err)
	task.Status = api.WorkerStatusComplete
	task.Result = &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", CoverageReview: &api.CoverageReview{Revision: binding.Subject.Facts.Revision, Assessments: []api.CoverageAssessment{}}}}
	setReviewWorkerTasks(mgr, func(context.Context, string) ([]api.WorkerTask, error) { return []api.WorkerTask{task}, nil })
	facts, err := mgr.Coverage.CoverageFacts(t.Context(), run, manifest)
	testutil.FailErr(t, "read reconciliation subject", err)
	raw, err := json.Marshal(api.CoverageReview{Revision: facts.Revision, Assessments: []api.CoverageAssessment{}})
	testutil.FailErr(t, "encode review", err)
	var accounted []string
	mgr.Verdicts.OnVerdictWorkersAccounted = func(_ context.Context, sessionID, _ string, jobs []string) error {
		if sessionID != run.SessionID {
			t.Fatalf("verdict accounted in session %q, want %q", sessionID, run.SessionID)
		}
		accounted = append(accounted, jobs...)
		return nil
	}
	ready := false
	mgr.Verdicts.WorkerJobsSettled = func(_ context.Context, owner string, jobs []string) (bool, error) {
		if owner != run.SessionID || len(jobs) != 1 || jobs[0] != task.ID {
			t.Fatalf("wrong review ownership %s %v", owner, jobs)
		}
		return ready, nil
	}
	ctx := workflowreview.WithOperationID(t.Context(), "unsettled")
	_, err = mgr.Verdicts.RecordReviewLoopVerdict(ctx, run.SessionID, map[string]string{"verdict": "SELECTED", "coverage": string(raw)}, nil, nil)
	if refusal := toolrejection.AsToolReject(err); refusal == nil || refusal.Code != policycode.SubmitVerdictReviewContextChanged || len(accounted) != 0 {
		t.Fatalf("unsettled review escaped validation: %v jobs=%v", err, accounted)
	}
	_, found, err := mgr.Store.Verdicts.GetVerdictOperation(t.Context(), "unsettled")
	testutil.FailErr(t, "look for unsettled verdict", err)
	if found {
		t.Fatal("unsettled verdict entered the outbox")
	}
	ready = true
	out, err := mgr.Verdicts.RecordReviewLoopVerdict(t.Context(), run.SessionID, map[string]string{"verdict": "SELECTED", "coverage": string(raw)}, nil, nil)
	testutil.FailErr(t, "accept final review", err)
	if len(accounted) != 1 || accounted[0] != task.ID {
		t.Fatalf("accounted jobs = %v, want only %q", accounted, task.ID)
	}
	if !out.Terminal {
		t.Fatalf("review did not settle: %+v", out)
	}
	run, err = mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "reload run", err)
	mgr.Coverage.Inventory = fakeInventory{run: []api.CodeScan{{ID: "later", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoveragePartial}}}
	retained, err := mgr.Coverage.CoverageFacts(t.Context(), run, manifest)
	testutil.FailErr(t, "read accepted report inputs", err)
	if retained.Revision != facts.Revision {
		t.Fatal("later evidence rewrote accepted report")
	}
}

func TestReviewInputFenceRejectsConcurrentChange(t *testing.T) {
	mgr, run, _, database := reviewAssignmentDatabaseFixture(t)
	revision, err := mgr.Store.Assignments.ReviewInputRevision(t.Context(), run.ID)
	testutil.FailErr(t, "read input epoch", err)
	raw, err := json.Marshal(runstate.AcceptedReviewInputs{Facts: reviewcoverage.Facts{InputRevision: revision}})
	testutil.FailErr(t, "encode accepted inputs", err)
	vars := runstate.SetHostVar(nil, "accepted_review_subjects."+run.CurrentPhase, string(raw))
	op := runstate.VerdictOperation{ToolCallID: "unchanged-input", RunID: run.ID, SourceRevision: run.Revision, Phase: run.CurrentPhase, InputDigest: "unchanged", EvidenceRecordID: "record", EvidenceJSON: `{}`}
	_, _, err = mgr.Store.Verdicts.PrepareVerdictOperation(t.Context(), op)
	testutil.FailErr(t, "prepare unchanged acceptance", err)
	testutil.FailErr(t, "accept unchanged inputs", mgr.Store.Verdicts.CommitVerdictOperation(t.Context(), op, run, "", vars, runstate.ReviewOutcome{Valid: true, Terminal: true}))
	op.ToolCallID, op.SourceRevision, op.EvidenceRecordID = "changed-input", run.Revision, "changed-record"
	_, _, err = mgr.Store.Verdicts.PrepareVerdictOperation(t.Context(), op)
	testutil.FailErr(t, "prepare changed acceptance", err)
	_, err = database.ExecContext(t.Context(), "UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id=?", run.ID)
	testutil.FailErr(t, "simulate concurrent ledger update", err)
	rejected := toolrejection.AsToolReject(mgr.Store.Verdicts.CommitVerdictOperation(t.Context(), op, run, "", vars, runstate.ReviewOutcome{Valid: true, Terminal: true}))
	if rejected == nil || rejected.Code != policycode.SubmitVerdictReviewContextChanged {
		t.Fatalf("stale acceptance = %+v", rejected)
	}
	retained, _, err := mgr.Store.Verdicts.GetVerdictOperation(t.Context(), op.ToolCallID)
	testutil.FailErr(t, "read refused receipt", err)
	if retained.Status != "prepared" {
		t.Fatalf("refused input committed receipt: %+v", retained)
	}
	accepted, found, err := mgr.Store.Verdicts.GetVerdictOperation(t.Context(), "unchanged-input")
	testutil.FailErr(t, "read prior accepted receipt", err)
	if !found || accepted.Status != "committed" || accepted.EvidenceRecordID != "record" {
		t.Fatalf("stale acceptance rewrote prior receipt: %+v", accepted)
	}
}

type failingReviewEvidence struct {
	inspector.EvidenceStore
	fail     bool
	appended int
}

func (s *failingReviewEvidence) Append(ctx context.Context, dir string, record evidence.Record) error {
	if s.fail {
		return errors.New("injected publication failure")
	}
	s.appended++
	return s.EvidenceStore.Append(ctx, dir, record)
}

// A verdict row whose inputs change before its commit leaves nothing.
func TestAVerdictRowWithChangedInputsHasNoEffect(t *testing.T) {
	r := startFencedReview(t)
	r.rows.BeforeApply = func() {
		_, err := r.database.ExecContext(t.Context(), "UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id=?", r.run.ID)
		testutil.FailErr(t, "change input", err)
	}
	_, err := r.rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, r.verdict)
	reject := workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictReviewContextChanged)
	if reject.Data["action"] != "refresh_context" {
		t.Fatalf("refusal = %+v", reject.Data)
	}
	testutil.FailErr(t, "recover", r.mgr.Verdicts.RecoverVerdictOperations(t.Context()))
	if r.ledger.appended != 0 || len(r.accounted) != 0 {
		t.Fatalf("a refused verdict had effects: appended=%d accounted=%v", r.ledger.appended, r.accounted)
	}
}

// A committed verdict keeps its acceptance when what follows fails. Recovery
// finishes it once, from what was accepted.
func TestVerdictAcceptancePrecedesEvidenceAndRecoveryDoesNotRevalidate(t *testing.T) {
	for _, tc := range []struct {
		name           string
		fault, recover func(*fencedReview)
	}{
		{
			name:    "failed publication",
			fault:   func(r *fencedReview) { r.ledger.fail = true },
			recover: func(r *fencedReview) { r.ledger.fail = false },
		},
		{
			name:    "stopped host",
			fault:   func(r *fencedReview) { r.rows.Stop = true },
			recover: func(*fencedReview) {},
		},
		{
			name:    "missing accounting",
			fault:   func(r *fencedReview) { r.mgr.Verdicts.OnVerdictWorkersAccounted = nil },
			recover: func(r *fencedReview) { r.mgr.Verdicts.OnVerdictWorkersAccounted = r.account },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startFencedReview(t)
			tc.fault(r)
			given, err := r.rows.Insert(t.Context(), "sess-1", runrows.GiveVerdict, r.verdict)
			testutil.FailErr(t, "give verdict", err)
			op, found, err := r.mgr.Store.Verdicts.GetVerdictOperation(t.Context(), given[0].RowID)
			testutil.FailErr(t, "read acceptance", err)
			if !found || op.Status != "committed" || op.EvidencePublished || len(r.accounted) != 0 {
				t.Fatalf("acceptance = %+v, accounted = %v", op, r.accounted)
			}
			tc.recover(r)
			setReviewWorkerTasks(r.mgr, func(context.Context, string) ([]api.WorkerTask, error) {
				return nil, errors.New("recovery must not judge the inputs again")
			})
			testutil.FailErr(t, "recover", r.mgr.Verdicts.RecoverVerdictOperations(t.Context()))
			published := r.ledger.appended
			testutil.FailErr(t, "recover again", r.mgr.Verdicts.RecoverVerdictOperations(t.Context()))
			op, _, err = r.mgr.Store.Verdicts.GetVerdictOperation(t.Context(), given[0].RowID)
			testutil.FailErr(t, "read published acceptance", err)
			if !op.EvidencePublished || published == 0 || r.ledger.appended != published || !slices.Equal(r.accounted, []string{"review"}) {
				t.Fatalf("acceptance = %+v, appended = %d then %d, accounted = %v", op, published, r.ledger.appended, r.accounted)
			}
		})
	}
}

// fencedReview is a review that one worker's finished report settles.
type fencedReview struct {
	mgr       *workflow.RunManager
	run       *api.WorkflowRun
	database  db.Handle
	rows      *workflowrowstest.Writer
	ledger    *failingReviewEvidence
	verdict   map[string]any
	accounted []string
}

func (r *fencedReview) account(_ context.Context, _, _ string, jobs []string) error {
	r.accounted = append(r.accounted, jobs...)
	return nil
}

func startFencedReview(t *testing.T) *fencedReview {
	t.Helper()
	mgr, run, manifest, database := reviewAssignmentDatabaseFixture(t)
	task := api.WorkerTask{ID: "review", WorkflowRunID: run.ID, WorkflowPhase: run.CurrentPhase, AgentType: "auditor"}
	bindReview(t, mgr, database, run, &task)
	binding, err := mgr.Assignments.TaskCoverageAssignment(t.Context(), &task)
	testutil.FailErr(t, "read binding", err)
	task.Status = api.WorkerStatusComplete
	task.Result = &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", CoverageReview: &api.CoverageReview{Revision: binding.Subject.Facts.Revision, Assessments: []api.CoverageAssessment{}}}}
	setReviewWorkerTasks(mgr, func(context.Context, string) ([]api.WorkerTask, error) { return []api.WorkerTask{task}, nil })
	facts, err := mgr.Coverage.CoverageFacts(t.Context(), run, manifest)
	testutil.FailErr(t, "read facts", err)
	dir := t.TempDir()
	r := &fencedReview{
		mgr: mgr, run: run, database: database, rows: workflowrowstest.New(t, database, mgr),
		ledger: &failingReviewEvidence{EvidenceStore: inspector.NewJSONLStore(inspector.DefaultEvidenceDir)},
		verdict: map[string]any{
			"verdict":        map[string]any{"verdict": "SELECTED", "coverage": map[string]any{"revision": facts.Revision, "assessments": []any{}}},
			"cited_evidence": []any{map[string]any{"handle": "read#1"}},
		},
	}
	mgr.Verdicts.EvidenceStore = r.ledger
	mgr.Verdicts.EvidenceProjectDir = func(context.Context, string) (string, error) { return dir, nil }
	mgr.Verdicts.WorkerJobsSettled = func(context.Context, string, []string) (bool, error) { return true, nil }
	mgr.Verdicts.OnVerdictWorkersAccounted = r.account
	return r
}
