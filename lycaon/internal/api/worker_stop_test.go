package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (e *workerHistoryTestEnv) stopWorker(workerID string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/v1/workers/"+workerID+"/stop", nil))
	return rec
}

// However a stop is ordered with the settlement of the round it interrupts,
// nothing of the worker is left to run and the coordinator still has to be told.
func TestStopLeavesNothingOfTheWorkerToRun(t *testing.T) {
	personStops := func(t *testing.T, h *roundHistory) {
		rec := h.env.stopWorker(h.worker.WorkerID)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("stop status = %d: %s", rec.Code, rec.Body.String())
		}
		var stopped wire.WorkerStopResponse
		testutil.FailErr(t, "decode stop", json.Unmarshal(rec.Body.Bytes(), &stopped))
		if stopped.WorkerID != h.worker.WorkerID || stopped.Withdrawn {
			t.Fatalf("stopped = %+v, want worker %s stopped and still open", stopped, h.worker.WorkerID)
		}
	}
	workflowShutsDown := func(t *testing.T, h *roundHistory) {
		cancel := &worker.CancelService{Queue: h.env.queue, Tasks: h.env.tasks}
		testutil.FailErr(t, "abort workers", cancel.AbortAllWorkers(t.Context(), h.env.sessionID, h.env.projectID, "workflow stopped"))
	}
	for stopName, stop := range map[string]func(*testing.T, *roundHistory){
		"a person stops the worker": personStops,
		"its workflow shuts down":   workflowShutsDown,
	} {
		for _, settledFirst := range []bool{false, true} {
			name := stopName + " before the round settles"
			if settledFirst {
				name = stopName + " after the round admitted another"
			}
			t.Run(name, func(t *testing.T) {
				h := newRoundHistory(t, newWorkerHistoryTestEnv(t), "scout")
				first := h.begin(t, "")
				claimed := h.claim(t, first)
				open := first
				if settledFirst {
					if open = h.deliver(t, claimed, wire.CompletionLegStatusPartial, nil); open == "" {
						t.Fatal("a delivered part was not followed by a round")
					}
				}
				stop(t, h)
				if !settledFirst {
					// The worker's own report arrives after the stop.
					ok, err := h.env.queue.Complete(t.Context(), claimed, wire.WorkerResult{
						Status: string(wire.WorkerSummaryStatusPartial), Provenance: wire.WorkerResultProvenanceCompleteLeg,
						CompletionReport: &wire.WorkerCompletionReport{LegStatus: wire.CompletionLegStatusPartial},
					})
					testutil.FailErr(t, "late report", err)
					if ok {
						t.Fatal("a stopped round settled again with its late report")
					}
				}
				if left := h.openJob(t); left != "" {
					t.Fatalf("job %s is still open after the stop", left)
				}
				if job, ok := h.env.tasks.Get(open); !ok || job.Status != wire.WorkerStatusCanceled {
					t.Fatalf("stopped job = %+v, want canceled", job)
				}
				summary, err := h.env.records.ReadStateSummary(t.Context(), h.coord, h.worker.WorkerID)
				testutil.FailErr(t, "state summary", err)
				if !slices.Contains(summary.UnaccountedJobs, open) {
					t.Fatalf("unaccounted jobs = %v, want %s: the coordinator did not ask for this stop", summary.UnaccountedJobs, open)
				}
				if rec := h.env.stopWorker(h.worker.WorkerID); rec.Code != http.StatusAccepted {
					t.Fatalf("stop of a stopped worker = %d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body.String())
				}
			})
		}
	}
}

// A person stops a worker by its record, so no unfinished row may lack one.
func TestAJobIsShownOnceItIsAWorkersRound(t *testing.T) {
	env := newWorkerHistoryTestEnv(t)
	env.queue.SetEventOutbox(eventoutbox.New(env.sqlDB, events.NewMemoryHub()))
	h := newRoundHistory(t, env, "scout")
	jobID := uuid.NewString()
	_, err := env.queue.Enqueue(t.Context(), wire.WorkerTask{
		ID: jobID, ProjectID: env.projectID, ParentSessionID: env.sessionID, ChildSessionID: h.childID,
		AgentType: "implementer", ExecutionTarget: wire.ExecutionTargetLocal, Status: wire.WorkerStatusHeld,
		Prompt: "Deliver in parts", Brief: "Deliver in parts", Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue", err)
	shown := func() []wire.WorkerTask {
		page, err := env.tasks.ListSessionPage(t.Context(), worker.SessionPageQuery{
			ProjectID: env.projectID, SessionID: env.sessionID, Limit: 10,
		})
		testutil.FailErr(t, "list workers", err)
		return slices.DeleteFunc(page.Workers, func(row wire.WorkerTask) bool { return row.ID != jobID })
	}
	if rows := shown(); len(rows) != 0 {
		t.Fatalf("shown before its round is recorded: %+v", rows)
	}
	_, err = env.records.AdmitRound(t.Context(), h.coord, workerrecords.Op{ID: uuid.NewString()}, h.worker.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, StartedBy: wire.WorkerRoundStartedByDispatch, ExecutionTarget: string(wire.ExecutionTargetLocal),
	})
	testutil.FailErr(t, "admit round", err)
	testutil.FailErr(t, "release", env.queue.ReleaseAdmitted(t.Context(), jobID))
	rows := shown()
	if len(rows) != 1 || rows[0].WorkerRecordID != h.worker.WorkerID {
		t.Fatalf("shown = %+v, want one row naming worker %s", rows, h.worker.WorkerID)
	}
	var announced, unnamed int
	testutil.FailErr(t, "announced", env.sqlDB.QueryRowContext(t.Context(),
		"SELECT count(*), coalesce(sum(instr(data_json, ?) = 0), 0) FROM event_outbox WHERE topic = 'worker' AND instr(data_json, ?) > 0",
		h.worker.WorkerID, jobID).Scan(&announced, &unnamed))
	if announced == 0 || unnamed != 0 {
		t.Fatalf("%d events announced the job, %d without its worker", announced, unnamed)
	}
}

func TestStopOfAnUnknownWorkerIsNotFound(t *testing.T) {
	if rec := newWorkerHistoryTestEnv(t).stopWorker(uuid.NewString()); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}
