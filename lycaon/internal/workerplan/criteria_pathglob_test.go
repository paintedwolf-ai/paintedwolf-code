package workerplan_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFileModifiedCriterionMatchesPathglobCovers(t *testing.T) {
	env := newPlanEnv(t)
	for _, tc := range []struct {
		name      string
		criterion string
		modified  []string
		wantPass  bool
		wantDet   string
	}{
		{"double_star_rejects_non_matching_file", "file:modified:**/*.go", []string{"notes.md"}, false, "file_unmodified"},
		{"double_star_accepts_matching_file", "file:modified:**/*.go", []string{"a/b.go"}, true, ""},
		{"middle_double_star_rejects_wrong_file", "file:modified:internal/**/x.go", []string{"internal/a/y.go"}, false, "file_unmodified"},
		{"middle_double_star_accepts_matching_file", "file:modified:internal/**/x.go", []string{"internal/a/x.go"}, true, ""},
		{"directory_target_accepts_descendant_file", "file:modified:internal/a", []string{"internal/a/y.go"}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcomes, err := env.svc.EvaluateCriteria(t.Context(), workerplan.DeliveryInput{
				Worker:       workerrecords.Worker{Criteria: []string{tc.criterion}},
				JobComplete:  true,
				Summary:      "done",
				ChangeReport: &api.WorkerChangeReport{ChangedPaths: tc.modified},
			})
			testutil.FailErr(t, tc.name, err)
			want := workerrecords.CriterionOutcome{Criterion: tc.criterion, Passed: tc.wantPass, Detail: tc.wantDet}
			if len(outcomes) != 1 || outcomes[0] != want {
				t.Fatalf("%s: outcomes = %+v, want %+v", tc.name, outcomes, want)
			}
		})
	}
}
