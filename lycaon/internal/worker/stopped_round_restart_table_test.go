package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestStoppedRoundPreservesKeptChangesAcrossRestartAndUnreadableStop covers
// the #4139 state x moment x restart matrix: canceling a round with kept
// changes keeps those changes pending across queue reopen/restart, and an
// unreadable worker_stops table fails stop queries without losing the round.
func TestStoppedRoundPreservesKeptChangesAcrossRestartAndUnreadableStop(t *testing.T) {
	cases := []struct {
		name           string
		initialStatus  api.WorkerStatus
		checkpointID   string
		wantMergeState api.WorkerMergeStatus
	}{
		{
			name:           "running_with_kept_changes",
			initialStatus:  api.WorkerStatusRunning,
			checkpointID:   "cp-kept-running",
			wantMergeState: api.WorkerMergeStatusPending,
		},
		{
			name:           "running_without_changes",
			initialStatus:  api.WorkerStatusRunning,
			checkpointID:   "",
			wantMergeState: api.WorkerMergeStatusAborted,
		},
		{
			name:           "held_for_decision_with_kept_changes",
			initialStatus:  api.WorkerStatusHeld,
			checkpointID:   "cp-kept-held",
			wantMergeState: api.WorkerMergeStatusPending,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-4139")
			const jobID = "job-4139"
			_, err := q.store.db.ExecContext(ctx, `
				INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, hold_reason, scope_json, workspace_relpath, prompt, brief, created_at)
				VALUES (?, ?, 'parent-4139', 'implementer', ?, ?, '{"mode":"write"}', 'worker-branches/lane-4139', 'work', 'work', '2026-05-01T12:00:00Z')`,
				jobID, testdbseed.DefaultProjectID, string(tc.initialStatus),
				func() string {
					if tc.initialStatus == api.WorkerStatusHeld {
						return "decision"
					}
					return ""
				}(),
			)
			testutil.FailErr(t, "seed job", err)

			// Verify unreadable worker_stops surfaces an error and does not silently succeed.
			_, err = q.store.db.ExecContext(ctx, `ALTER TABLE worker_stops RENAME TO hidden_worker_stops`)
			testutil.FailErr(t, "hide worker_stops", err)
			_, stopErr := q.RequestCancellation(ctx, jobID, workerrecords.NewStop(workerrecords.StopByPerson, "stop"))
			if stopErr == nil {
				t.Fatal("RequestCancellation succeeded with unreadable worker_stops")
			}
			_, err = q.store.db.ExecContext(ctx, `ALTER TABLE hidden_worker_stops RENAME TO worker_stops`)
			testutil.FailErr(t, "restore worker_stops", err)

			won, err := q.store.CancelJob(ctx, jobID, &api.WorkerResult{Status: "canceled"}, keptChanges{checkpointID: tc.checkpointID})
			testutil.FailErr(t, "CancelJob", err)
			if !won {
				t.Fatal("CancelJob did not win CAS")
			}

			// Simulate host restart by opening a fresh SQLServices over the same DB.
			restarted := NewSQLServices(q.store.db, 1)
			reloaded, ok, err := restarted.Queue.reads.ReadTask(ctx, jobID)
			testutil.FailErr(t, "ReadTask after restart", err)
			if !ok || reloaded == nil {
				t.Fatal("job missing after restart")
			}
			if reloaded.Status != api.WorkerStatusCanceled {
				t.Fatalf("status after restart = %q, want canceled", reloaded.Status)
			}
			if reloaded.MergeStatus != tc.wantMergeState {
				t.Fatalf("merge_status after restart = %q, want %q", reloaded.MergeStatus, tc.wantMergeState)
			}
			if _, err := db.New(q.store.db).GetWorkerDecisionByJob(ctx, jobID); !db.IsNoRows(err) {
				t.Fatalf("decision survived cancellation: %v", err)
			}
		})
	}
}
