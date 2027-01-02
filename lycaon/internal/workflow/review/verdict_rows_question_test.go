package review_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workflowrowstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
	"github.com/lycaon/lycaon/pkg/api"
)

// A verdict that asks for another investigation needs an open claim with a
// question that can be investigated. Its refusal names the question, and no
// round is counted.
func TestAVerdictRowNamesTheQuestionThatCannotBeInvestigated(t *testing.T) {
	question := map[string]any{"missing_fact": "Who can call it", "obligations": []any{"no-such-obligation"}}
	for _, tc := range []struct {
		name, status string
		question     map[string]any
		reason, id   string
	}{
		{"no open claim", "held", nil, "open_question_required", ""},
		{"open claim without a question", "unresolved", nil, "question_fields_required", "question/c1"},
		{"question about something unknown", "unresolved", question, "unknown_obligation", "question/c1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, run, manifest, database := reviewAssignmentDatabaseFixture(t, func(m *workflowdef.Manifest) {
				judge := m.PhaseDefs[1].ReviewLoop
				judge.FollowupAttempts = 2
				judge.VerdictSchema = map[string]string{"verdict": "SELECTED|NEEDS_INVESTIGATION", "claims": workflowdef.VerdictClaimsType, "coverage": workflowdef.VerdictCoverageType}
				judge.ClaimStatuses = map[string]workflowdef.ClaimClass{"held": workflowdef.ClaimHeld, "unresolved": workflowdef.ClaimOpen}
			})
			facts, err := mgr.Coverage.CoverageFacts(t.Context(), run, manifest)
			testutil.FailErr(t, "load scope", err)
			claim := map[string]any{"id": "c1", "title": "Boundary", "statement": "Anyone can call it", "status": tc.status}
			if tc.question != nil {
				claim["question"] = tc.question
			}
			_, err = workflowrowstest.New(t, database, mgr).Insert(t.Context(), "sess-1", runrows.GiveVerdict, map[string]any{"verdict": map[string]any{
				"verdict": "NEEDS_INVESTIGATION", "claims": []any{claim},
				"coverage": api.CoverageReview{Revision: facts.Revision, Assessments: []api.CoverageAssessment{}},
			}})
			reject := workflowrowstest.RequireRefusal(t, err, policycode.SubmitVerdictQuestionInvalid)
			if reject.Data["reason"] != tc.reason || reject.Data["question_id"] != tc.id {
				t.Fatalf("refusal = %+v, want %s for %q", reject.Data, tc.reason, tc.id)
			}
			requireRound(t, mgr, run, "judge", 0)
		})
	}
}
