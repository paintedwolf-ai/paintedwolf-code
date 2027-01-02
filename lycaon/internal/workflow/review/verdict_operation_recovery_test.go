package review_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
)

func TestRecoverPreparedVerdictOperation(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := context.Background()
	run := walkPlanRunToReview(ctx, t, mgr, blueprintMgr, "sess-1")
	input := runstate.VerdictSubmission{SessionID: "sess-1", Verdict: map[string]string{
		"verdict": "NEEDS_REVISION", "bullets": "verify section is missing",
	}}
	raw, err := json.Marshal(input)
	testutil.FailErr(t, "marshal verdict input", err)
	digest := sha256.Sum256(raw)
	op := runstate.VerdictOperation{ToolCallID: "recover-verdict-call", RunID: run.ID, SourceRevision: run.Revision,
		Phase: run.CurrentPhase, InputDigest: hex.EncodeToString(digest[:]), EvidenceRecordID: "recover-evidence", EvidenceJSON: string(raw)}
	_, _, err = mgr.Store.Verdicts.PrepareVerdictOperation(ctx, op)
	testutil.FailErr(t, "prepare verdict operation", err)
	testutil.FailErr(t, "recover verdict operation", mgr.Verdicts.RecoverVerdictOperations(ctx))
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get recovered vars", err)
	if attempt := runstate.ReviewLoopAttempt(vars, "review"); attempt != 1 {
		t.Fatalf("attempt = %d want 1", attempt)
	}
	stored, found, err := mgr.Store.Verdicts.GetVerdictOperation(ctx, op.ToolCallID)
	testutil.FailErr(t, "get verdict operation", err)
	if !found || stored.Status != "committed" {
		t.Fatalf("verdict status = %q found=%v", stored.Status, found)
	}
}

// TestRecoverVerdictOperationConvergesWhenRunGone: a pending journal row whose run was
// canceled resolves terminally at recovery, so it is neither re-listed on every boot
// nor fatal to serve.
func TestRecoverVerdictOperationConvergesWhenRunGone(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := context.Background()
	run := walkPlanRunToReview(ctx, t, mgr, blueprintMgr, "sess-1")
	input := runstate.VerdictSubmission{SessionID: "sess-1", Verdict: map[string]string{
		"verdict": "NEEDS_REVISION", "bullets": "verify section is missing",
	}}
	raw, err := json.Marshal(input)
	testutil.FailErr(t, "marshal verdict input", err)
	digest := sha256.Sum256(raw)
	op := runstate.VerdictOperation{ToolCallID: "orphan-verdict-call", RunID: run.ID, SourceRevision: run.Revision,
		Phase: run.CurrentPhase, InputDigest: hex.EncodeToString(digest[:]), EvidenceRecordID: "orphan-evidence", EvidenceJSON: string(raw)}
	_, _, err = mgr.Store.Verdicts.PrepareVerdictOperation(ctx, op)
	testutil.FailErr(t, "prepare verdict operation", err)

	_, err = mgr.Controls.Cancel(ctx, run.ID, "user canceled")
	testutil.FailErr(t, "cancel run", err)

	testutil.FailErr(t, "recover verdict operations", mgr.Verdicts.RecoverVerdictOperations(ctx))

	stored, found, err := mgr.Store.Verdicts.GetVerdictOperation(ctx, op.ToolCallID)
	testutil.FailErr(t, "get verdict operation", err)
	if !found || stored.Status != "diverged" {
		t.Fatalf("verdict status = %q found=%v, want diverged", stored.Status, found)
	}
	pending, err := mgr.Store.Verdicts.PendingVerdictOperations(ctx)
	testutil.FailErr(t, "list pending", err)
	if len(pending) != 0 {
		t.Fatalf("pending after recovery = %+v, want none (recovery must converge)", pending)
	}

	// A live duplicate of the diverged tool call gets an honest error, not a retry.
	if _, err := mgr.Verdicts.RecordReviewLoopVerdict(workflowreview.WithOperationID(ctx, op.ToolCallID), "sess-1", input.Verdict, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "can no longer apply") {
		t.Fatalf("diverged replay err = %v, want 'can no longer apply'", err)
	}
}

// TestRecoverVerdictOperationRebasesRevisionDrift: same run and phase but the revision
// advanced after prepare (a failed first attempt) — recovery rebases and commits instead
// of wedging on the revision CAS forever.
func TestRecoverVerdictOperationRebasesRevisionDrift(t *testing.T) {
	mgr, _, blueprintMgr, projectDir := testManagerWithRegistry(t)
	ctx := context.Background()
	run := walkPlanRunToReview(ctx, t, mgr, blueprintMgr, "sess-1")
	input := runstate.VerdictSubmission{SessionID: "sess-1", Verdict: map[string]string{
		"verdict": "NEEDS_REVISION", "bullets": "verify section is missing",
	}}
	raw, err := json.Marshal(input)
	testutil.FailErr(t, "marshal verdict input", err)
	digest := sha256.Sum256(raw)
	op := runstate.VerdictOperation{ToolCallID: "drift-verdict-call", RunID: run.ID, SourceRevision: run.Revision,
		Phase: run.CurrentPhase, InputDigest: hex.EncodeToString(digest[:]), EvidenceRecordID: "drift-evidence", EvidenceJSON: string(raw)}
	_, _, err = mgr.Store.Verdicts.PrepareVerdictOperation(ctx, op)
	testutil.FailErr(t, "prepare verdict operation", err)

	// Advance the run revision under the same phase (unrelated vars write).
	fresh, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars", err)
	testutil.FailErr(t, "bump revision", mgr.Store.State.UpdateVars(ctx, fresh, projectDir, runstate.SetHostVar(vars, "drift.marker", "1")))

	testutil.FailErr(t, "recover verdict operations", mgr.Verdicts.RecoverVerdictOperations(ctx))

	stored, found, err := mgr.Store.Verdicts.GetVerdictOperation(ctx, op.ToolCallID)
	testutil.FailErr(t, "get verdict operation", err)
	if !found || stored.Status != "committed" {
		t.Fatalf("verdict status = %q found=%v, want committed after rebase", stored.Status, found)
	}
	after, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get recovered vars", err)
	if attempt := runstate.ReviewLoopAttempt(after, "review"); attempt != 1 {
		t.Fatalf("attempt = %d want 1", attempt)
	}
}

// TestRecoverVerdictOperationUndecodableInputResolves: a corrupt journal row resolves
// terminally with the diagnostic on the row instead of erroring every boot.
func TestRecoverVerdictOperationUndecodableInputResolves(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := context.Background()
	run := walkPlanRunToReview(ctx, t, mgr, blueprintMgr, "sess-1")
	digest := sha256.Sum256([]byte("[]"))
	op := runstate.VerdictOperation{ToolCallID: "corrupt-verdict-call", RunID: run.ID, SourceRevision: run.Revision,
		Phase: run.CurrentPhase, InputDigest: hex.EncodeToString(digest[:]), EvidenceRecordID: "corrupt-evidence", EvidenceJSON: "[]"}
	_, _, err := mgr.Store.Verdicts.PrepareVerdictOperation(ctx, op)
	testutil.FailErr(t, "prepare verdict operation", err)

	testutil.FailErr(t, "recover verdict operations", mgr.Verdicts.RecoverVerdictOperations(ctx))

	stored, found, err := mgr.Store.Verdicts.GetVerdictOperation(ctx, op.ToolCallID)
	testutil.FailErr(t, "get verdict operation", err)
	if !found || stored.Status != "diverged" {
		t.Fatalf("verdict status = %q found=%v, want diverged", stored.Status, found)
	}
	if !strings.Contains(stored.Error, "invalid") {
		t.Fatalf("row diagnostic = %q, want decode reason", stored.Error)
	}
}
