package session

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerFinishRequiresCurrentJobAcceptanceWhileToolsRemain(t *testing.T) {
	for _, tc := range []struct {
		name        string
		invoke      bool
		acceptedJob string
		blocked     bool
	}{
		{name: "prose only", invoke: true, blocked: true},
		{name: "accepted", invoke: true, acceptedJob: "job-worker"},
		{name: "other job", invoke: true, acceptedJob: "other", blocked: true},
		{name: "budget exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, child, task, repositories := workerCloseoutHarness(t)
			if tc.acceptedJob != "" {
				testdbseed.InsertWorkerJob(t, repositories.DB(), tc.acceptedJob, child.ID)
				testutil.FailErr(t, "deliver", repositories.Deliveries.Accept(t.Context(), workerdeliveries.Delivery{JobID: tc.acceptedJob, Report: &api.WorkerReportAcceptance{
					WorkerID: tc.acceptedJob, Report: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "Observed result"}, Grounding: &api.CitationGrounding{},
				}}))
			}
			reject, blocked := mgr.Coordinator.Guards.BeforeFinish(workercontext.WithJob(t.Context(), task.ID), child, nil, "Worker prose", guidance.CloseoutDraft{}, "", true, nil, tc.invoke)
			if blocked != tc.blocked || (blocked && (reject == nil || reject.Code() != policycode.WorkerReportRequired)) {
				t.Fatalf("finish blocked=%v refusal=%v; want blocked=%v", blocked, reject, tc.blocked)
			}
		})
	}
}
