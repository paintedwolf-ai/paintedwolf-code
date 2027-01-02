package review_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type readLedger struct{ path, line string }

func (l readLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return evidence.AssembleLedger([]evidence.Record{{
		Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: l.path,
		Body: []string{"1|" + l.line}, LineRanges: []evidence.LineRange{{Start: 1, End: 1}},
	}}), nil
}

// The reviewer's digest names what the workers of its own run cited.
func TestReviewDigestCarriesCitationsOfTheRunsWorkers(t *testing.T) {
	mgr, sessions, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"rltest@1.0.0": reviewLoopTestManifest()})
	run, err := startRun(t.Context(), mgr, "sess-1", "rltest", "1.0.0")
	testutil.FailErr(t, "start run", err)
	mgr.Verdicts.Evidence.WorkerTasks = func(_ context.Context, runID string) ([]api.WorkerTask, error) {
		if runID != run.ID {
			return nil, nil
		}
		return []api.WorkerTask{{ID: "job-run"}}, nil
	}
	deliver := func(jobID, path, line string) {
		accepted, err := workercompletion.AcceptWorkerReport(t.Context(), jobID, workercompletion.WorkerSummaryEvalInput{
			AgentType: orchestration.ProfileCodeReviewer, ChildSessionID: "child-" + jobID, ProjectDir: t.TempDir(),
			Ledger: readLedger{path: path, line: line},
			Report: workercompletion.WorkerCompletionReport{
				LegStatus: "complete", Brief: "Reviewed the package.",
				Findings: []workercompletion.WorkerFinding{{Path: path, Line: 1, Excerpt: line}},
			},
		})
		testutil.FailErr(t, "accept report of "+jobID, err)
		testutil.FailErr(t, "deliver report of "+jobID, sessions.Transcript.AppendMessages(t.Context(), "sess-1", api.Message{
			ID: "summary-" + jobID, Role: api.MessageRoleSystem, Content: "worker finished",
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID: jobID, AgentType: orchestration.ProfileCodeReviewer, Status: api.WorkerSummaryStatusComplete,
				Grounding: workercompletion.CitationGroundingWire(accepted.Grounding),
			},
		}))
	}
	deliver("job-run", "auth/login.go", "package auth")
	deliver("job-elsewhere", "billing/invoice.go", "package billing")

	testutil.FailErr(t, "stamp evidence", mgr.Verdicts.Evidence.StampEvidence(t.Context(), run, 0))
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read scaffold vars", err)
	digest, _ := vars["evidence_digest"].(string)
	if !strings.Contains(digest, "auth/login.go:1") || !strings.Contains(digest, "package auth") {
		t.Fatalf("digest = %q, want the citation of the run's worker", digest)
	}
	if strings.Contains(digest, "billing/invoice.go") {
		t.Fatalf("digest = %q, holds a citation of a worker outside the run", digest)
	}
}
