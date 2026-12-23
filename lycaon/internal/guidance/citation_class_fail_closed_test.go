package guidance

import "testing"

// citationClassesWithUnknown is every declared class, the unset zero value and
// one value past the last declared class.
func citationClassesWithUnknown() []closeoutCitationClass {
	var out []closeoutCitationClass
	for c := closeoutCitationUnset; c <= closeoutCitationClassEnd; c++ {
		out = append(out, c)
	}
	return out
}

// For every citation class, plus unset and one unknown value, a draft citation
// is grounded only for the grounded class and accepted only for the grounded and
// survey classes.
func TestDraftCitationOutcomeFollowsDeclaredClass(t *testing.T) {
	for _, class := range citationClassesWithUnknown() {
		got := draftCitationResolution(OccurrenceResolution{}, closeoutFindingOutcome{class: class, offender: "a.go:3"}, "token", "HANDLE", "UNVERIFIABLE")
		if grounded := got.Outcome == CitationGrounded; grounded != (class == closeoutCitationGrounded) {
			t.Errorf("class %d: outcome %q", class, got.Outcome)
		}
		accepted := class == closeoutCitationGrounded || class == closeoutCitationSurvey
		if got.Rejected() == accepted {
			t.Errorf("class %d: rejected = %v", class, got.Rejected())
		}
		if got.Rejected() && (got.Code == "" || got.Offender == "") {
			t.Errorf("class %d: rejected without code or offender: %+v", class, got)
		}
	}
}

// For every citation class, plus unset and one unknown value, a worker finding
// adds no offender only when its citation is grounded or empty.
func TestWorkerCitationOffendersFollowDeclaredClass(t *testing.T) {
	finding := WorkerFindingInput{Path: "a.go", Line: 3}
	for _, class := range citationClassesWithUnknown() {
		classify := func(WorkerFindingInput) closeoutFindingOutcome {
			return closeoutFindingOutcome{class: class, offender: "a.go:3"}
		}
		_, notObserved, unverifiable, survey := sortCloseoutFindingOutcomes([]WorkerFindingInput{finding}, classify)
		offenders := len(notObserved) + len(unverifiable) + len(survey)
		silent := class == closeoutCitationGrounded || class == closeoutCitationEmpty
		if (offenders == 0) != silent {
			t.Errorf("class %d: offenders not observed %v, unverifiable %v, survey %v", class, notObserved, unverifiable, survey)
		}
	}
}

// A refused class with no offender of its own still names the citation, so the
// rejection points at what to repair.
func TestRefusedCitationWithoutOffenderNamesTheCitation(t *testing.T) {
	finding := WorkerFindingInput{Path: "a.go", Line: 3}
	for _, class := range citationClassesWithUnknown() {
		draft := draftCitationResolution(OccurrenceResolution{}, closeoutFindingOutcome{class: class}, "token", "HANDLE", "UNVERIFIABLE")
		if draft.Outcome == CitationUnverifiable && draft.Offender != "token" {
			t.Errorf("class %d: draft offender %q", class, draft.Offender)
		}
		classify := func(WorkerFindingInput) closeoutFindingOutcome { return closeoutFindingOutcome{class: class} }
		_, _, unverifiable, _ := sortCloseoutFindingOutcomes([]WorkerFindingInput{finding}, classify)
		for _, offender := range unverifiable {
			if offender != formatFindingOffender(finding) {
				t.Errorf("class %d: worker offender %q", class, offender)
			}
		}
	}
}
