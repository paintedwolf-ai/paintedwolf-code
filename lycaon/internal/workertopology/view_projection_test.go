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
	sessionID string
	records   *workerrecords.Store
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
	worker.SetSettlementContinuation(services.Queue, records, nil)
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
		sessionID: sessionID,
		records:   records,
		queue:     services.Queue,
		tasks:     tasks,
		rt:        rt,
		batch:     batch,
		unit:      units[0],
		overrides: overrides,
	}
}

func (f *unitStateFixture) actor() workerrecords.Actor {
	return workerrecords.Actor{
		SessionID:   f.sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: f.sessionID,
	}
}

func (f *unitStateFixture) claimAndComplete(t *testing.T, res api.WorkerResult) *api.WorkerTask {
	t.Helper()
	claimed, err := f.queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ClaimedBy:       "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim", err)
	won, err := f.queue.Complete(t.Context(), claimed, res)
	if err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}
	return claimed
}

// Closing a worker after it delivered an accepted result must preserve the
// round's settled outcome so the finished batch stays done for both close reasons.
func TestClosedWorkerAfterDeliveryKeepsBatchDone(t *testing.T) {
	for _, reason := range []string{workerrecords.CloseWithdrawn, workerrecords.CloseChatDeleted} {
		t.Run("delivered then closed ("+reason+")", func(t *testing.T) {
			f := newUnitStateFixture(t)
			f.dispatch(t)
			f.claimAndComplete(t, api.WorkerResult{
				Status:  string(api.WorkerSummaryStatusComplete),
				Summary: "audit complete",
				CompletionReport: &api.WorkerCompletionReport{
					LegStatus: api.CompletionLegStatusComplete,
				},
			})

			_, err := f.records.Close(t.Context(), f.actor(), workerrecords.Op{ID: "close-" + reason}, f.unit.WorkerID, reason)
			testutil.FailErr(t, "Close", err)

			unit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
			testutil.FailErr(t, "GetUnit", err)
			if unit.Status != api.LegStatusComplete {
				t.Fatalf("unit status = %q, want %q", unit.Status, api.LegStatusComplete)
			}
			batch, err := f.rt.GetBatch(t.Context(), f.batch.ID)
			testutil.FailErr(t, "GetBatch", err)
			if batch.Status != orchestration.TopologyBatchDone {
				t.Fatalf("batch status = %q, want %q", batch.Status, orchestration.TopologyBatchDone)
			}
			statuses, err := f.rt.WorkflowWorkStatuses(t.Context(), f.runID)
			testutil.FailErr(t, "WorkflowWorkStatuses", err)
			if statuses[f.unit.WorkID] != api.LegStatusComplete {
				t.Fatalf("WorkflowWorkStatuses[%q] = %q, want %q", f.unit.WorkID, statuses[f.unit.WorkID], api.LegStatusComplete)
			}
		})
	}

	t.Run("closed without a settled round is canceled", func(t *testing.T) {
		f := newUnitStateFixture(t)
		_, err := f.records.Close(t.Context(), f.actor(), workerrecords.Op{ID: "close-early"}, f.unit.WorkerID, workerrecords.CloseWithdrawn)
		testutil.FailErr(t, "Close", err)

		unit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
		testutil.FailErr(t, "GetUnit", err)
		if unit.Status != api.LegStatusCanceled {
			t.Fatalf("unit status = %q, want %q", unit.Status, api.LegStatusCanceled)
		}
		batch, err := f.rt.GetBatch(t.Context(), f.batch.ID)
		testutil.FailErr(t, "GetBatch", err)
		if batch.Status != orchestration.TopologyBatchFailed {
			t.Fatalf("batch status = %q, want %q", batch.Status, orchestration.TopologyBatchFailed)
		}
	})

	t.Run("closed after unreported round is failed", func(t *testing.T) {
		f := newUnitStateFixture(t)
		f.dispatch(t)
		f.claimAndComplete(t, api.WorkerResult{
			Status:  string(api.WorkerSummaryStatusComplete),
			Summary: "ended without report",
		})
		_, err := f.records.Close(t.Context(), f.actor(), workerrecords.Op{ID: "close-unreported"}, f.unit.WorkerID, workerrecords.CloseWithdrawn)
		testutil.FailErr(t, "Close", err)

		unit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
		testutil.FailErr(t, "GetUnit", err)
		if unit.Status != api.LegStatusFailed {
			t.Fatalf("unit status = %q, want %q", unit.Status, api.LegStatusFailed)
		}
	})
}

// A blocked completion report fails the unit and carries what stood in its way;
// partial completes only when no continuation round follows, and is never
// readable as complete while a next round is admitted.
func TestBlockedPartialAndContinuationRoundProjection(t *testing.T) {
	t.Run("blocked maps to failed with worker reason", func(t *testing.T) {
		f := newUnitStateFixture(t)
		f.dispatch(t)
		f.claimAndComplete(t, api.WorkerResult{
			Status:     string(api.WorkerSummaryStatusPartial),
			Provenance: api.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &api.WorkerCompletionReport{
				LegStatus:     api.CompletionLegStatusBlocked,
				RemainingRisk: []string{"Missing database credentials"},
			},
		})

		unit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
		testutil.FailErr(t, "GetUnit", err)
		if unit.Status != api.LegStatusFailed {
			t.Fatalf("unit status = %q, want %q", unit.Status, api.LegStatusFailed)
		}
		if unit.Summary != "Missing database credentials" {
			t.Fatalf("unit summary = %q, want %q", unit.Summary, "Missing database credentials")
		}
		batch, err := f.rt.GetBatch(t.Context(), f.batch.ID)
		testutil.FailErr(t, "GetBatch", err)
		if batch.Status != orchestration.TopologyBatchFailed {
			t.Fatalf("batch status = %q, want %q", batch.Status, orchestration.TopologyBatchFailed)
		}
	})

	t.Run("partial without next round is complete", func(t *testing.T) {
		f := newUnitStateFixture(t)
		f.dispatch(t)
		// With Provenance unset or MaxRounds reached, no continuation round is admitted.
		f.claimAndComplete(t, api.WorkerResult{
			Status:  string(api.WorkerSummaryStatusPartial),
			Summary: "partial findings delivered",
			CompletionReport: &api.WorkerCompletionReport{
				LegStatus: api.CompletionLegStatusPartial,
				Brief:     "partial findings delivered",
			},
		})

		unit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
		testutil.FailErr(t, "GetUnit", err)
		if unit.Status != api.LegStatusComplete {
			t.Fatalf("unit status = %q, want %q", unit.Status, api.LegStatusComplete)
		}
	})

	t.Run("partial with continuation round is never readable as complete", func(t *testing.T) {
		f := newUnitStateFixture(t)
		job1 := f.dispatch(t)
		// Even if observed directly on round 1 with NextRound set (CarriesOn),
		// the unit must not project as complete.
		claimed1, err := f.queue.ClaimNext(t.Context(), worker.ClaimRequest{
			ProjectID:       testdbseed.DefaultProjectID,
			ClaimedBy:       "fixture",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim round 1", err)
		if claimed1.ID != job1 {
			t.Fatalf("claimed = %q, want %q", claimed1.ID, job1)
		}

		// Before settlement: running, not complete.
		beforeUnit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
		testutil.FailErr(t, "GetUnit before settlement", err)
		if beforeUnit.Status == api.LegStatusComplete {
			t.Fatalf("unit status before settlement = %q, must not be complete", beforeUnit.Status)
		}

		// Complete round 1 with partial + CompleteLeg provenance: round 1 settles
		// and round 2 is admitted in one transaction.
		won, err := f.queue.Complete(t.Context(), claimed1, api.WorkerResult{
			Status:     string(api.WorkerSummaryStatusPartial),
			Provenance: api.WorkerResultProvenanceCompleteLeg,
			Summary:    "part 1 done",
			CompletionReport: &api.WorkerCompletionReport{
				LegStatus: api.CompletionLegStatusPartial,
				Brief:     "part 1 done",
			},
		})
		if err != nil || !won {
			t.Fatalf("complete round 1: won=%v err=%v", won, err)
		}

		// Immediately after settlement: round 2 is already the latest round
		// (queued/dispatched), never complete.
		midUnit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
		testutil.FailErr(t, "GetUnit between rounds", err)
		if midUnit.Status == api.LegStatusComplete {
			t.Fatalf("unit status while next round admitted = %q, must not be complete", midUnit.Status)
		}
		if midUnit.Status != api.LegStatusDispatched {
			t.Fatalf("unit status while next round admitted = %q, want %q", midUnit.Status, api.LegStatusDispatched)
		}

		// Also verify the standing CarriesOn guard directly: a settled round
		// with NextRound > 0 and NextRefused == "" never projects as complete.
		f2 := newUnitStateFixture(t)
		j2 := f2.dispatch(t)
		f2.claimAndComplete(t, api.WorkerResult{
			Status:  string(api.WorkerSummaryStatusPartial),
			Summary: "part 1",
			CompletionReport: &api.WorkerCompletionReport{
				LegStatus: api.CompletionLegStatusPartial,
			},
		})
		f2.override(j2, func(task *api.WorkerTask) {
			task.Result.NextRound = 2
			task.Result.NextRefused = ""
		})
		carriesUnit, err := f2.rt.GetUnit(t.Context(), f2.batch.ID, f2.unit.ID)
		testutil.FailErr(t, "GetUnit with CarriesOn", err)
		if carriesUnit.Status == api.LegStatusComplete {
			t.Fatalf("unit status with CarriesOn = %q, must not be complete", carriesUnit.Status)
		}
		if carriesUnit.Status != api.LegStatusDispatched {
			t.Fatalf("unit status with CarriesOn = %q, want %q", carriesUnit.Status, api.LegStatusDispatched)
		}

		// Release round 1's runtime so round 2 can be claimed, then complete round 2.
		testutil.FailErr(t, "mark round 1 delivered", f.queue.MarkOutcomeDelivered(t.Context(), claimed1.ID))
		f.claimAndComplete(t, api.WorkerResult{
			Status:     string(api.WorkerSummaryStatusComplete),
			Provenance: api.WorkerResultProvenanceCompleteLeg,
			Summary:    "all done",
			CompletionReport: &api.WorkerCompletionReport{
				LegStatus: api.CompletionLegStatusComplete,
			},
		})
		doneUnit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.unit.ID)
		testutil.FailErr(t, "GetUnit after round 2", err)
		if doneUnit.Status != api.LegStatusComplete {
			t.Fatalf("unit status after round 2 = %q, want %q", doneUnit.Status, api.LegStatusComplete)
		}
	})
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
