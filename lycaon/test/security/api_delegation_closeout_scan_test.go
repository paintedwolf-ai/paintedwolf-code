package security

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerseed"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDelegationCloseoutWithoutSecurityEvidenceGatePending(t *testing.T) {
	stageEmptyHintsAndSuppressions(t)
	projectDir := t.TempDir()
	evidenceStore := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)

	sqlDB := testdbfixture.Open(t, "store.db")
	_ = testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)

	store, obligation := commitSecurityLanding(t, sqlDB, projectDir, "dep-closeout")
	checker := &scan.SecurityCloseoutChecker{
		Store:    store,
		Evidence: evidenceStore,
	}

	ctx := context.Background()
	records := workerrecords.New(sqlDB)
	actor := workerrecords.Actor{SessionID: "sess-closeout", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-closeout"}
	planned, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-leg-1"}, workerrecords.WorkerSpec{
		Name:           "leg-1",
		AgentType:      "implementer",
		ScopeMode:      workerrecords.ScopeWrite,
		Charter:        api.WorkerTaskCharter{Goal: "implement landed change"},
		BlueprintPath:  "plans/test.md",
		WorkflowWorkID: "leg-1",
		Criteria:       []string{"job:complete"},
	})
	testutil.FailErr(t, "CreateWorker", err)
	jobID := "job-closeout-plan"
	now := timelayout.Format(time.Now().UTC())
	queue := worker.NewSQLServices(sqlDB, 1).Queue
	workerseed.SendNext(t, sqlDB, queue, planned.WorkerID, api.WorkerTask{
		ID: jobID, ParentSessionID: "sess-closeout", WorkspacePath: projectDir, WorkflowWorkID: "leg-1",
		AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
	})
	round := workerseed.Finish(t, sqlDB, queue, workerseed.Claim(t, queue, jobID), api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
	_, err = db.New(sqlDB).RecordWorkerResultCriteriaOutcomes(ctx, db.RecordWorkerResultCriteriaOutcomesParams{
		CriteriaOutcomesJson: workerrecords.EncodeCriteriaOutcomes([]workerrecords.CriterionOutcome{{Criterion: "job:complete", Passed: true}}),
		ResultID:             round.ResultID,
	})
	testutil.FailErr(t, "RecordWorkerResultCriteriaOutcomes", err)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('land-closeout-1', ?, ?, ?)`, jobID, projectDir, now)
	testutil.FailErr(t, "insert landed_changes", err)
	_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "land-leg-1"}, round.ResultID, workerrecords.Change{
		State: workerrecords.ChangeLanded, LandedChangeID: "land-closeout-1",
	})
	testutil.FailErr(t, "SetChange landed", err)

	planDeps := plantest.Deps(records)
	planDeps.Jobs = worker.NewSQLServices(sqlDB, 1).Tasks
	planDeps.Security = checker
	planDeps.HostDataDir = func(context.Context, string) (string, error) { return projectDir, nil }
	planSvc := plantest.New(t, planDeps)
	verdict, err := planSvc.CheckSessionCloseout(ctx, "sess-closeout", projectDir)
	testutil.FailErr(t, "CheckSessionCloseout", err)
	if verdict.OK || verdict.Gap != workerplan.GapScanPending {
		t.Fatalf("expected a pending scan gate without evidence, got %+v", verdict)
	}

	completeSecurityLanding(t, store, evidenceStore, projectDir, obligation)

	verdict, err = planSvc.CheckSessionCloseout(ctx, "sess-closeout", projectDir)
	testutil.FailErr(t, "CheckSessionCloseout after ingest", err)
	if !verdict.OK {
		t.Fatalf("expected closeout pass after ingested evidence: %+v", verdict)
	}

	// MCP meta.guidance alone does not satisfy gate evidence (no JSONL anchors).
	metaOnly := evidence.Record{
		GateType:    string(evidence.GateTypeSecurity),
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts: map[string]any{
			"guidance": []api.ScanGuidanceSummary{{Code: "SCAN_SQL_INJECTION", Message: "from mcp"}},
		},
	}
	ok, _ := inspector.EvidenceAnchored(metaOnly)
	if ok {
		t.Fatal("MCP guidance-only record must not satisfy security gate anchors")
	}
}
