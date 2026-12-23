package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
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
	personStops := func(t *testing.T, h *roundHistory, open string) {
		rec := h.env.stopWorker(h.worker.WorkerID)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("stop status = %d: %s", rec.Code, rec.Body.String())
		}
		var stopped wire.WorkerStopResponse
		testutil.FailErr(t, "decode stop", json.Unmarshal(rec.Body.Bytes(), &stopped))
		if stopped.WorkerID != h.worker.WorkerID || stopped.JobID != open {
			t.Fatalf("stopped = %+v, want job %s", stopped, open)
		}
	}
	workflowShutsDown := func(t *testing.T, h *roundHistory, _ string) {
		cancel := &worker.CancelService{Queue: h.env.queue}
		testutil.FailErr(t, "abort workers", cancel.AbortAllWorkers(t.Context(), h.env.sessionID, h.env.projectID, "workflow stopped"))
	}
	for stopName, stop := range map[string]func(*testing.T, *roundHistory, string){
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
				stop(t, h, open)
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
				if job, ok := h.env.queue.Get(open); !ok || job.Status != wire.WorkerStatusCanceled {
					t.Fatalf("stopped job = %+v, want canceled", job)
				}
				summary, err := h.env.records.ReadStateSummary(t.Context(), h.coord, h.worker.WorkerID)
				testutil.FailErr(t, "state summary", err)
				if !slices.Contains(summary.UnaccountedJobs, open) {
					t.Fatalf("unaccounted jobs = %v, want %s: the coordinator did not ask for this stop", summary.UnaccountedJobs, open)
				}
				if rec := h.env.stopWorker(h.worker.WorkerID); rec.Code != http.StatusConflict {
					t.Fatalf("stop of a stopped worker = %d, want %d: %s", rec.Code, http.StatusConflict, rec.Body.String())
				}
			})
		}
	}
}

func TestStopOfAnUnknownWorkerIsNotFound(t *testing.T) {
	if rec := newWorkerHistoryTestEnv(t).stopWorker(uuid.NewString()); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}
