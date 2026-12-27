package worker

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnreadableRoundScopePreservesWorkspaceAndRejectsEarlierEvidence(t *testing.T) {
	for _, path := range []string{"report", "retention", "cancel without inspection", "cancel after inspection"} {
		t.Run(path, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			claimed := f.claim(t)
			q := f.queue
			_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json='[]' WHERE id=?`, claimed.ID)
			testutil.FailErr(t, "damage scope after binding", err)
			task, ok, err := q.store.readTask(t.Context(), claimed.ID)
			testutil.FailErr(t, "read bound task", err)
			if !ok || task.WorkspaceKind != api.WorkerWorkspaceKindUnreadable || task.WorkspaceRoot == "" {
				t.Fatalf("lost unreadable binding: %+v", task)
			}
			switch path {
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
