package workeroutcomes

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries/deliverytest"
	"github.com/lycaon/lycaon/pkg/api"
)

// A worker that could only read owes no check of changes; one whose folder was
// not surveyed still does.
func TestMissingChangeReportCountsOnlyForAWorkerWithAFolder(t *testing.T) {
	summaries := &Summaries{deliveries: deliverytest.Of(), verification: stubSummaryVerification{}}
	for _, kind := range api.AllWorkerWorkspaceKindValues() {
		want := workercompletion.EvidenceStatusUnmet
		if kind == api.WorkerWorkspaceKindProject || kind == api.WorkerWorkspaceKindReviewedState {
			want = workercompletion.EvidenceStatusSatisfied
		}
		task := &api.WorkerTask{ID: "job", ChildSessionID: "chat", WorkspaceKind: kind}
		proof, _ := summaries.committedProof(t.Context(), task, nil, t.TempDir(), nil)
		if got, reason, _ := workercompletion.SourceEvidenceView(proof); got != want {
			t.Errorf("%s: check of changes is %s (%s), want %s", kind, got, reason, want)
		}
	}
}
