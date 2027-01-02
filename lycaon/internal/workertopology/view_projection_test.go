package workertopology_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubTaskReads struct {
	worker.WorkerTasks
	override func(jobID string, task *api.WorkerTask) *api.WorkerTask
}

func (s *stubTaskReads) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	task, ok, err := s.WorkerTasks.ReadTask(ctx, jobID)
	if err != nil || !ok || task == nil || s.override == nil {
		return task, ok, err
	}
	return s.override(jobID, task), true, nil
}

// A workflow's unit projection must agree with workerstate.View when a worker
// is paused, waiting on a prerequisite or decision, or ended without a report.
func TestWorkflowUnitProjectionAgreesWithWorkerState(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *unitStateFixture)
		want  api.LegStatus
	}{
		{
			name: "paused run holds worker",
			setup: func(t *testing.T, f *unitStateFixture) {
				jobID := f.dispatch(t)
				f.override(jobID, func(task *api.WorkerTask) {
					task.Status = api.WorkerStatusHeld
					task.HoldReason = string(workerstate.HeldByPause)
				})
			},
			want: api.LegStatusHeld,
		},
		{
			name: "prerequisite wait holds worker",
			setup: func(t *testing.T, f *unitStateFixture) {
				jobID := f.dispatch(t)
				f.override(jobID, func(task *api.WorkerTask) {
					task.Status = api.WorkerStatusPending
					task.AfterWorkers = []string{"earlier-job"}
					task.Dependencies = nil
				})
			},
			want: api.LegStatusHeld,
		},
		{
			name: "decision wait holds worker",
			setup: func(t *testing.T, f *unitStateFixture) {
				jobID := f.dispatch(t)
				f.override(jobID, func(task *api.WorkerTask) {
					task.Status = api.WorkerStatusHeld
					task.HoldReason = string(workerstate.HeldForDecision)
				})
			},
			want: api.LegStatusHeld,
		},
		{
			name: "completed job without completion report fails",
			setup: func(t *testing.T, f *unitStateFixture) {
				f.dispatch(t)
				claimed, err := f.queue.ClaimNext(t.Context(), worker.ClaimRequest{
					ProjectID:       testdbseed.DefaultProjectID,
					ClaimedBy:       "fixture",
					ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "claim", err)
				won, err := f.queue.Complete(t.Context(), claimed, api.WorkerResult{
					Status:  string(api.WorkerSummaryStatusComplete),
					Summary: "ended without report",
				})
				if err != nil || !won {
					t.Fatalf("complete unreported: won=%v err=%v", won, err)
				}
			},
			want: api.LegStatusFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnitStateFixture(t)
			tc.setup(t, f)

			unit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
			testutil.FailErr(t, "GetUnit", err)
			if unit.Status != tc.want {
				t.Errorf("GetUnit status = %q, want %q", unit.Status, tc.want)
			}

			statuses, err := f.rt.WorkflowWorkStatuses(t.Context(), f.runID)
			testutil.FailErr(t, "WorkflowWorkStatuses", err)
			if statuses[f.unit.WorkID] != tc.want {
				t.Errorf("WorkflowWorkStatuses[%q] = %q, want %q", f.unit.WorkID, statuses[f.unit.WorkID], tc.want)
			}
		})
	}
}

type unitStateFixture struct {
	runID     string
	queue     *worker.SQLQueue
	tasks     *stubTaskReads
	rt        *workertopology.Runtime
	batch     *orchestration.TopologyBatch
	unit      orchestration.TopologyUnit
	overrides map[string]func(*api.WorkerTask)
}

func newUnitStateFixture(t *testing.T) *unitStateFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "unit-state.db")
	const sessionID, runID = "coord-unit-state", "wf-unit-state"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	insertWorkflowRun(t, sqlDB, runID, sessionID)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 4)
	services.Queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	overrides := map[string]func(*api.WorkerTask){}
	tasks := &stubTaskReads{
		WorkerTasks: services.Tasks,
		override: func(jobID string, task *api.WorkerTask) *api.WorkerTask {
			fn := overrides[jobID]
			if fn == nil {
				return task
			}
			cp := *task
			fn(&cp)
			return &cp
		},
	}
	rt := workertopology.New(records, services.Queue, tasks)
	rt.Coordination = admissiontest.Allow()

	batch, units, err := rt.CreateBatch(t.Context(), orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: runID,
		Pattern:       orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{
		{WorkID: "stage-scan", AgentType: "path-explorer", Prompt: "Scan paths", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	return &unitStateFixture{
		runID:     runID,
		queue:     services.Queue,
		tasks:     tasks,
		rt:        rt,
		batch:     batch,
		unit:      units[0],
		overrides: overrides,
	}
}

func (f *unitStateFixture) dispatch(t *testing.T) string {
	t.Helper()
	dispatched, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.unit.ID)
	testutil.FailErr(t, "DispatchUnit", err)
	return dispatched.JobID
}

func (f *unitStateFixture) override(jobID string, fn func(*api.WorkerTask)) {
	f.overrides[jobID] = fn
}
