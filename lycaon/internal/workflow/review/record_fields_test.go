package review

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Every field read_review returns is a column of review_runs, review_assignments or review_subjects or a recorded drop.
func TestReadReviewIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t,
		[]reflect.Type{
			reflect.TypeFor[reviewSummaryResult](),
			reflect.TypeFor[reviewAssignmentsResult](),
			reflect.TypeFor[reviewAssignmentItem](),
			reflect.TypeFor[reviewSubjectResult](),
		},
		recordtest.Rows{
			reflect.TypeFor[reviewSummaryResult]():     recordrelations.ReviewRuns,
			reflect.TypeFor[reviewAssignmentsResult](): recordrelations.ReviewAssignments,
			reflect.TypeFor[reviewAssignmentItem]():    recordrelations.ReviewAssignments,
			reflect.TypeFor[reviewSubjectResult]():     recordrelations.ReviewSubjects,
		},
		recordrelations.ReviewRuns,
		recordrelations.ReviewAssignments,
		recordrelations.ReviewSubjects,
	)
}
