package worker

import (
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnreadableRoundScopePreservesWorkspaceAndRejectsEarlierEvidence(t *testing.T) {
	for _, damage := range []string{`[]`, `{"mode":"typo"}`} {
		t.Run(damage, func(t *testing.T) { testDamagedRound(t, damage) })
	}
}
func testDamagedRound(t *testing.T, damage string) {
	for _, path := range []string{"claim and enrich", "report", "retention", "cancel without inspection", "cancel after inspection"} {
		t.Run(path, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			claimed := f.claim(t)
			q := f.queue
			_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json=? WHERE id=?`, damage, claimed.ID)
			testutil.FailErr(t, "damage scope after binding", err)
			task, ok, err := q.store.readTask(t.Context(), claimed.ID)
			testutil.FailErr(t, "read bound task", err)
			if !ok || task.WorkspaceKind != api.WorkerWorkspaceKindUnreadable || task.WorkspaceRoot == "" {
				t.Fatalf("lost unreadable binding: %+v", task)
			}
			switch path {
			case "claim and enrich":
				if _, err := q.Branches.ClaimWorkerBranch(t.Context(), task.ID); !errors.Is(err, ErrWorkerBranchClaimFailed) {
					t.Fatalf("branch admission: %v", err)
				}
				service := workerworkspace.New(nil, nil, nil)
				service.SetTasks(q.reads)
				service.SetBranches(q.Branches)
				out, err := service.Enrich(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: task.ID}})
				if err == nil || out.Source.WorkerBranchRoot != "" || out.Source.SourceWorkspaceKind == api.SourceWorkspaceKindProject {
					t.Fatalf("enriched damaged job: %+v %v", out.Source, err)
				}
				if _, err := q.Branches.prepareCompletion(t.Context(), task, true); err == nil {
					t.Fatal("completed with invalid scope")
				}
			case "report":
				result := hostCancellationResult(t.Context(), *task, ChangeReportDeps{})
				requireUnknownRound(t, result.ChangeReport)
			case "retention":
				kept := q.Branches.keepChanges(t.Context(), task, true)
				if !kept.held || kept.unsaved == nil || kept.changes.observed || kept.changes.Err == nil {
					t.Fatalf("retention: %+v", kept)
				}
				if got := q.Branches.inspectRound(t.Context(), task, true); got.observed || got.Err == nil {
					t.Fatalf("inspection: %+v", got)
				}
			default:
				if path == "cancel without inspection" && !f.recovery.ReleaseSpaceReserve() {
					t.Fatal("could not release the cancellation reserve")
				}
				result := api.WorkerResult{Status: "canceled", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"previous.go"}, ReceiptCount: 3, SettledCheckIds: []string{"previous"}}}
				testutil.FailErr(t, "cancel unreadable job", q.Cancel(t.Context(), task.ID, &result))
				stopped, ok := q.reads.Get(task.ID)
				if !ok || stopped.Status != api.WorkerStatusCanceled || stopped.Result == nil || stopped.WorkspaceRoot != task.WorkspaceRoot {
					t.Fatalf("lost canceled binding: %+v", stopped)
				}
				for _, report := range []*api.WorkerChangeReport{result.ChangeReport, stopped.Result.ChangeReport} {
					requireUnknownRound(t, report)
					if report.ReceiptCount != 3 {
						t.Errorf("receipt count: %d", report.ReceiptCount)
					}
				}
				if released, err := q.store.releaseBranch(t.Context(), task.ID, true, f.manager); released || !errors.Is(err, workspace.ErrBranchRetained) {
					t.Fatalf("release damaged job: %v %v", released, err)
				}
				_, err := os.Stat(task.WorkspaceRoot)
				testutil.FailErr(t, "retained workspace", err)
			}
		})
	}
}

func requireUnknownRound(t *testing.T, report *api.WorkerChangeReport) {
	t.Helper()
	if report == nil || !report.WorkspaceDirty || len(report.ChangedPaths) != 0 || report.Changed != nil || len(report.SettledCheckIds) != 0 || report.SourceRevision != "" {
		t.Fatalf("unexpected evidence for unreadable round: %+v", report)
	}
}

func TestDamagedScopeDoesNotAdmitWorkOrBlockIndependentJobs(t *testing.T) {
	for _, raw := range []string{`[]`, `{"mode":"typo"}`} {
		t.Run(raw, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			q := f.queue
			ctx := t.Context()
			enqueue := func(mode api.TaskScopeMode) (string, error) {
				return q.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: mode}, AgentType: "implementer", Prompt: "work", Brief: "work"})
			}
			if _, err := enqueue("typo"); !errors.Is(err, workerrecords.ErrInvalidScope) {
				t.Fatalf("unknown scope admitted: %v", err)
			}
			id, err := enqueue(api.TaskScopeModeWrite)
			testutil.FailErr(t, "enqueue producer", err)
			_, err = q.store.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json=? WHERE id=?`, raw, id)
			testutil.FailErr(t, "damage pending scope", err)
			claim := func() (*api.WorkerTask, error) {
				return q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			}
			if _, err := claim(); !errors.Is(err, workerrecords.ErrInvalidScope) {
				t.Fatalf("claim damaged scope: %v", err)
			}
			task, ok, err := q.store.readTask(ctx, id)
			if err != nil || !ok || task.Status != api.WorkerStatusPending || task.WorkspaceRoot != "" {
				t.Fatalf("claim did not roll back: %+v %v", task, err)
			}
			if kept := q.Branches.keepChanges(ctx, task, false); kept.any() || kept.unsaved != nil {
				t.Fatalf("retained a nonexistent folder: %+v", kept)
			}
			if inspect, err := needsRoundInspection(task); inspect || err != nil {
				t.Fatalf("unbound inspection: %v %v", inspect, err)
			}
			var result api.WorkerResult
			testutil.FailErr(t, "cancel unbound job", q.Cancel(ctx, id, &result))
			if result.ChangeReport != nil && result.ChangeReport.WorkspaceDirty {
				t.Fatalf("unbound cancellation: %+v", result)
			}
			_, err = q.store.db.ExecContext(ctx, `UPDATE worker_jobs SET status='complete',result_json='{"status":"complete"}' WHERE id=?`, id)
			testutil.FailErr(t, "seed earlier completed job", err)
			upstream, ok, err := q.store.readTask(ctx, id)
			if err != nil || !ok || api.WorkerOutputReady(upstream) {
				t.Fatalf("damaged prerequisite ready: %+v %v", upstream, err)
			}
			consumer, err := enqueue(api.TaskScopeModeRead)
			testutil.FailErr(t, "enqueue dependent", err)
			_, err = q.store.db.ExecContext(ctx, `INSERT INTO worker_prerequisites(worker_job_id,prerequisite_id) VALUES(?,?)`, consumer, id)
			testutil.FailErr(t, "bind prerequisite", err)
			if _, _, err := q.store.readTask(ctx, consumer); !errors.Is(err, workerrecords.ErrInvalidScope) {
				t.Fatalf("loaded unreadable dependency: %v", err)
			}
			if _, err := claim(); !errors.Is(err, workerrecords.ErrInvalidScope) {
				t.Fatalf("claim bypassed dependency: %v", err)
			}
			other, err := enqueue("")
			testutil.FailErr(t, "enqueue unrelated reader", err)
			got, err := claim()
			if err != nil || got == nil || got.ID != other || got.EffectiveScope().Mode != api.TaskScopeModeRead {
				t.Fatalf("independent reader: %+v %v", got, err)
			}
		})
	}
}
