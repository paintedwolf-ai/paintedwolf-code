package reviewcoverage

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestReviewRequiresCurrentEvidenceForEveryObligationAndGap(t *testing.T) {
	facts := Facts{Obligations: []Fact{{ID: "auth", Kind: "planned_area"}}, Gaps: []Fact{{ID: "parse", Kind: "partial_parse"}}}
	facts.Seal()
	cite := []api.CitationGroundingCitedEvidence{{Handle: "file#1"}}
	review := api.CoverageReview{Revision: facts.Revision, Assessments: []api.CoverageAssessment{
		{ID: "auth", Disposition: Satisfied, Reason: "Boundary independently traced", CitedEvidence: cite},
		{ID: "parse", Disposition: Covered, Reason: "Manual trace covers parser limitation", Obligations: []string{"auth"}, CitedEvidence: cite},
	}}
	if err := Validate(facts, review); err != nil {
		t.Fatalf("coverage fixture: %v", err)
	}
	if Completeness(review) != "complete" {
		t.Fatal("covered scanner gap degraded a satisfied review")
	}
	for _, disposition := range []string{MaterialOpen, EssentialOpen} {
		review.Assessments[1].Disposition = disposition
		want := "mostly"
		if disposition == EssentialOpen {
			want = "incomplete"
		}
		if Completeness(review) != want {
			t.Fatalf("%s must produce %s", disposition, want)
		}
	}
	review.Assessments[1].Disposition = Immaterial
	if err := Validate(facts, review); err != nil {
		t.Fatalf("coverage fixture: %v", err)
	}
	review.Assessments[0].CitedEvidence = []api.CitationGroundingCitedEvidence{{Handle: "file#1", Path: "src/a.go", Line: 3, Excerpt: "x"}}
	if err := Validate(facts, review); err != nil {
		t.Fatalf("a handle naming its path was refused: %v", err)
	}
	review.Assessments[0].CitedEvidence = []api.CitationGroundingCitedEvidence{{Handle: "command#1", Excerpt: "exit status 0"}}
	if err := Validate(facts, review); err != nil {
		t.Fatalf("a result quoted by its handle was refused: %v", err)
	}
	tests := map[string]func(*api.CoverageReview){
		"stale":                   func(r *api.CoverageReview) { r.Revision = "old" },
		"missing":                 func(r *api.CoverageReview) { r.Assessments = r.Assessments[:1] },
		"unknown":                 func(r *api.CoverageReview) { r.Assessments[1].ID = "unknown" },
		"unsupported disposition": func(r *api.CoverageReview) { r.Assessments[1].Disposition = "ignored" },
		"unanchored":              func(r *api.CoverageReview) { r.Assessments[1].CitedEvidence = nil },
		"line without path": func(r *api.CoverageReview) {
			r.Assessments[1].CitedEvidence = []api.CitationGroundingCitedEvidence{{Handle: "file#1", Line: 3}}
		},
		"excerpt of nothing": func(r *api.CoverageReview) {
			r.Assessments[1].CitedEvidence = []api.CitationGroundingCitedEvidence{{Excerpt: "exit status 0"}}
		},
		"unmapped":            func(r *api.CoverageReview) { r.Assessments[1].Obligations = nil },
		"invented obligation": func(r *api.CoverageReview) { r.Assessments[1].Obligations = []string{"other"} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			r := review
			r.Assessments = append([]api.CoverageAssessment(nil), review.Assessments...)
			mutate(&r)
			if Validate(facts, r) == nil {
				t.Fatal("invalid assessment accepted")
			}
		})
	}
	// A repeated fact is the only defect of an otherwise complete review.
	repeated := review
	repeated.Assessments = append(slices.Clone(review.Assessments), review.Assessments[0])
	var invalid *ValidationError
	if err := Validate(facts, repeated); !errors.As(err, &invalid) || len(invalid.Issues) != 1 ||
		invalid.Issues[0].Kind != "duplicate_fact" || invalid.Issues[0].FieldPath != "assessments[2].id" || invalid.Issues[0].FactID != "auth" {
		t.Fatalf("repeated assessment = %v, want one duplicate_fact for auth", err)
	}
}

func TestReviewCannotWaiveUnfinishedEssentialWork(t *testing.T) {
	facts := Facts{Obligations: []Fact{{ID: "required", Blocking: true}}}
	facts.Seal()
	review := api.CoverageReview{Revision: facts.Revision, Assessments: []api.CoverageAssessment{{ID: "required", Disposition: Satisfied, Reason: "No issue found", CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "scan#1"}}}}}
	if Validate(facts, review) == nil {
		t.Fatal("unfinished required work was waived")
	}
	review.Assessments[0].Disposition = EssentialOpen
	if err := Validate(facts, review); err != nil {
		t.Fatalf("honest incomplete assessment refused: %v", err)
	}
}

// Every available repair must be accepted on resubmission, and blocking
// facts must never be waived by a normal disposition.
func TestCoverageDispositionsConserveRepairs(t *testing.T) {
	t.Parallel()
	cite := []api.CitationGroundingCitedEvidence{{Handle: "scan#1"}}
	for _, gap := range []bool{false, true} {
		for _, blocked := range []bool{false, true} {
			facts := Facts{Obligations: []Fact{{ID: "area", Blocking: blocked && !gap}}}
			review := api.CoverageReview{Assessments: []api.CoverageAssessment{{ID: "area", Disposition: Satisfied, Reason: "reviewed", CitedEvidence: cite}}}
			if gap {
				facts.Gaps = []Fact{{ID: "unparsed", Kind: "partial_parse", Blocking: blocked}}
				review.Assessments = append(review.Assessments, api.CoverageAssessment{ID: "unparsed", Obligations: []string{"area"}, Reason: "reviewed", CitedEvidence: cite})
			}
			facts.Seal()
			review.Revision = facts.Revision
			target := &review.Assessments[len(review.Assessments)-1]
			var accepted, repairs []string
			for _, value := range append(api.AllCoverageDispositionValues(), "", "unknown") {
				target.Disposition = string(value)
				err := Validate(facts, review)
				want := value.IsObligation()
				if gap {
					want = value.IsGap()
				}
				if blocked {
					want = target.Disposition == EssentialOpen
				}
				if (err == nil) != want {
					t.Fatalf("gap=%t blocking=%t disposition=%q: %v", gap, blocked, value, err)
				}
				if err == nil {
					accepted = append(accepted, target.Disposition)
					continue
				}
				var refusal *ValidationError
				if !errors.As(err, &refusal) || len(refusal.Issues) != 1 {
					t.Fatalf("unexpected refusal: %v", err)
				}
				issue := refusal.Issues[0]
				if issue.Kind != "disposition" || !issue.Repairable || issue.FactID != target.ID || issue.Actual != target.Disposition {
					t.Fatalf("misdirected repair: %+v", issue)
				}
				if repairs == nil {
					repairs = issue.Expected
				}
				if !slices.Equal(issue.Expected, repairs) {
					t.Fatalf("inconsistent repairs: %v / %v", issue.Expected, repairs)
				}
			}
			if len(accepted) == 0 || !slices.Equal(repairs, accepted) {
				t.Fatalf("gap=%t blocking=%t: suggested %v, accepted %v", gap, blocked, repairs, accepted)
			}
		}
	}
}

func TestAssessmentRepairsKeepEveryIndependentDefect(t *testing.T) {
	t.Parallel()
	facts := Facts{Obligations: []Fact{{ID: "area"}}, Gaps: []Fact{{ID: "gap"}}}
	facts.Seal()
	review := api.CoverageReview{Revision: facts.Revision, Assessments: []api.CoverageAssessment{
		{ID: "area", Disposition: Satisfied, Reason: " ", CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "scan#1"}}},
		{ID: "unknown", Disposition: Covered, Obligations: []string{"area"}, Reason: "reviewed", CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "scan#2"}}},
	}}
	err := Validate(facts, review)
	var refusal *ValidationError
	if !errors.As(err, &refusal) {
		t.Fatalf("expected structured repairs, got %v", err)
	}
	want := map[string]string{"missing_reason": "area", "missing_assessment": "gap", "unknown_fact": "unknown"}
	for _, issue := range refusal.Issues {
		if expected, ok := want[issue.Kind]; !ok || issue.FactID != expected || !issue.Repairable {
			t.Fatalf("unexpected repair: %+v", issue)
		}
		switch issue.Kind {
		case "unknown_fact":
			if issue.FieldPath != "assessments[1].id" || issue.Actual != "unknown" {
				t.Fatalf("misdirected replacement: %+v", issue)
			}
		case "missing_assessment":
			review.Assessments[1].ID = issue.FactID
		case "missing_reason":
			review.Assessments[0].Reason = "reviewed"
		}
		delete(want, issue.Kind)
	}
	if len(want) != 0 {
		t.Fatalf("missing repairs %v", want)
	}
	if err := Validate(facts, review); err != nil {
		t.Fatalf("repaired review: %v", err)
	}
}
