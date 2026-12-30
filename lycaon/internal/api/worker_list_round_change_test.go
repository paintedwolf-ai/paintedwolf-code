package api

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubHistoryTasks struct {
	worker.WorkerTasks
	tasks map[string]*wire.WorkerTask
	err   error
}

func (s stubHistoryTasks) ReadTask(_ context.Context, jobID string) (*wire.WorkerTask, bool, error) {
	if s.err != nil {
		return nil, false, s.err
	}
	t, ok := s.tasks[jobID]
	return t, ok, nil
}

func TestProjectHistoryRoundUsesRoundChangeAndPropagatesReadError(t *testing.T) {
	actor := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"}
	cases := []struct {
		name        string
		checkpoint  string
		changeState string
		accountedAt string
		writeScope  bool
		mergeStatus wire.WorkerMergeStatus
		want        wire.WorkerResultDisposition
	}{
		{
			name: "checkpoint_open", checkpoint: "cp-1", writeScope: true, mergeStatus: wire.WorkerMergeStatusPending,
			want: wire.WorkerResultOpen,
		},
		{
			name: "no_checkpoint_pending_write_is_open", writeScope: true, mergeStatus: wire.WorkerMergeStatusPending,
			want: wire.WorkerResultOpen,
		},
		{
			name: "no_checkpoint_applying_write_is_open", writeScope: true, mergeStatus: wire.WorkerMergeStatusApplying,
			want: wire.WorkerResultOpen,
		},
		{
			name: "checkpoint_with_merged_job_is_landed", checkpoint: "cp-1", writeScope: true, mergeStatus: wire.WorkerMergeStatusMerged,
			want: wire.WorkerResultLanded,
		},
		{
			name: "checkpoint_with_rejected_job_is_rejected", checkpoint: "cp-1", writeScope: true, mergeStatus: wire.WorkerMergeStatusRejected,
			want: wire.WorkerResultRejected,
		},
		{
			name: "shelved_disposition", checkpoint: "cp-1", changeState: workerrecords.ChangeShelved, writeScope: true, mergeStatus: wire.WorkerMergeStatusPending,
			want: wire.WorkerResultShelved,
		},
		{
			name: "no_checkpoint_aborted_unaccounted", writeScope: true, mergeStatus: wire.WorkerMergeStatusAborted,
			want: wire.WorkerResultUnaccounted,
		},
		{
			name: "no_checkpoint_aborted_accounted", accountedAt: "2026-12-26T00:00:00Z", writeScope: true, mergeStatus: wire.WorkerMergeStatusAborted,
			want: wire.WorkerResultAccounted,
		},
		{
			name: "read_only_unaccounted", writeScope: false, mergeStatus: wire.WorkerMergeStatusPending,
			want: wire.WorkerResultUnaccounted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode := wire.TaskScopeModeRead
			if tc.writeScope {
				mode = wire.TaskScopeModeWrite
			}
			svc := &Workers{
				tasks: stubHistoryTasks{
					tasks: map[string]*wire.WorkerTask{
						"job-1": {
							ID:              "job-1",
							ParentSessionID: "sess-coord",
							Status:          wire.WorkerStatusComplete,
							Scope:           &wire.TaskScope{Mode: mode},
							MergeStatus:     tc.mergeStatus,
						},
					},
				},
			}
			round := workerrecords.Round{
				Ordinal:      1,
				JobID:        "job-1",
				ResultID:     "res-1",
				CheckpointID: tc.checkpoint,
				SettledAt:    "2026-12-26T00:00:00Z",
			}
			dispMap := map[string]workerrecords.Disposition{
				"res-1": {ResultID: "res-1", ChangeState: tc.changeState, AccountedAt: tc.accountedAt},
			}
			got, err := svc.projectHistoryRound(t.Context(), actor, round, dispMap)
			if err != nil {
				t.Fatalf("projectHistoryRound: %v", err)
			}
			if got.ResultDisposition != tc.want {
				t.Fatalf("ResultDisposition = %q, want %q", got.ResultDisposition, tc.want)
			}
		})
	}

	t.Run("read_error_propagates", func(t *testing.T) {
		wantErr := errors.New("damaged job row")
		svc := &Workers{tasks: stubHistoryTasks{err: wantErr}}
		round := workerrecords.Round{Ordinal: 1, JobID: "job-1", ResultID: "res-1", SettledAt: "2026-12-26T00:00:00Z"}
		if _, err := svc.projectHistoryRound(t.Context(), actor, round, nil); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})
}
