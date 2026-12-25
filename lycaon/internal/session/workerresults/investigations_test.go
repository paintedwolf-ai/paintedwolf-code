package workerresults

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
)

// A review is out of date only when its job was read and does not fit it.
func TestInvestigationReviewIsStaleOnlyAgainstAJobThatWasRead(t *testing.T) {
	cards := NewCards(nil, nil, fakeTaskLookup{
		"unreadable": nil,
		"retried":    {ID: "retried", ParentSessionID: "parent", ChildSessionID: "child", Attempt: 2},
	}, nil)
	cards.SetInvestigations(struct{ InvestigationAssignments }{})
	for job, want := range map[string]error{
		"unreadable": errJobUnreadable,
		"retried":    workspace.ErrStale,
		"gone":       workspace.ErrStale,
	} {
		t.Run(job, func(t *testing.T) {
			review := InvestigationReview{JobID: job, ChildSessionID: "child", Attempt: 1, ResultHandle: "result"}
			_, err := cards.AdoptInvestigation(t.Context(), "parent", review, shell.Invocation{}, shell.Invocation{})
			if !errors.Is(err, want) || errors.Is(err, workspace.ErrStale) != errors.Is(want, workspace.ErrStale) {
				t.Fatalf("adopt = %v, want %v", err, want)
			}
		})
	}
}
