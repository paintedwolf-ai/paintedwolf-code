package watch

import (
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The end of an earlier round closes that round's question only, whenever the
// host hears of it. A worker keeps its name over its rounds.
func TestARoundClosesOnlyItsOwnQuestion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closed []string
		want   string
	}{
		{"the earlier round ends late", []string{"job-1"}, "open"},
		{"the asking round ends", []string{"job-2"}, "closed"},
		{"both end", []string{"job-2", "job-1"}, "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _, _, owner := openTestWatchStore(t)
			reg, err := store.Register(t.Context(), RegisterRequest{
				Owner: owner, Repeat: true,
				Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed", Handles: []string{"fixer"}}},
			})
			testutil.FailErr(t, "register", err)
			for _, job := range []string{"job-1", "job-2"} {
				_, err := store.RecordWorkerDecisionOpened(t.Context(), owner.SessionID, "fixer", job,
					api.WorkerDecisionRequest{WorkerID: job, Question: "Proceed?", Options: []string{"yes", "no"}})
				testutil.FailErr(t, job+" asks", err)
			}
			for _, job := range tc.closed {
				testutil.FailErr(t, job+" ends", store.RecordWorkerDecisionClosed(t.Context(), owner.SessionID, "fixer", job, "closed"))
			}
			view, err := store.Inspect(t.Context(), owner, reg.Handle)
			testutil.FailErr(t, "inspect", err)
			if got := view.DecisionStatus["fixer"]; got != tc.want {
				t.Fatalf("the question of job-2 reads %q, want %q", got, tc.want)
			}
		})
	}
}
