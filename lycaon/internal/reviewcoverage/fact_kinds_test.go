package reviewcoverage

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A gap leaves an assignment's scope exactly where its declared gate applies.
func TestEveryGatedFactKindLeavesTheScopeWhereItsGateApplies(t *testing.T) {
	wantByKind := map[string]struct {
		samePhase  bool
		otherPhase bool
	}{
		FactReviewQuestion: {samePhase: false, otherPhase: false},
		FactSupportingWork: {samePhase: false, otherPhase: true},
		FactWorkerScope:    {samePhase: false, otherPhase: true},
		FactSourceScope:    {samePhase: true, otherPhase: true},
		"undeclared":       {samePhase: true, otherPhase: true},
	}

	// Every entry in factGates must have an explicit expectation above.
	for kind := range factGates {
		if _, ok := wantByKind[kind]; !ok {
			t.Fatalf("factGates contains untested kind %q; add an explicit expectation", kind)
		}
	}

	for kind, want := range wantByKind {
		for _, tc := range []struct {
			phase    string
			wantKept bool
		}{
			{phase: "review", wantKept: want.samePhase},
			{phase: "other", wantKept: want.otherPhase},
		} {
			gap := Fact{ID: kind + "/" + tc.phase, Kind: kind, Subject: "s", Phase: "review"}
			assignment := Assign(Facts{Gaps: []Fact{gap}}, api.CoverageReview{}, tc.phase)
			kept := len(assignment.Facts.Gaps) == 1
			if kept != tc.wantKept {
				t.Errorf("%s in phase %s kept = %v, want %v", kind, tc.phase, kept, tc.wantKept)
			}
		}
	}

	// A previous-phase worker_scope gap stays in scope and changes the assignment
	// revision, while a same-phase worker_scope gap leaves the revision stable.
	base := Assign(Facts{}, api.CoverageReview{}, "verify")
	samePhaseWorkerGap := Assign(Facts{
		Gaps: []Fact{{ID: "w-same", Kind: FactWorkerScope, Subject: "worker-1", Phase: "verify"}},
	}, api.CoverageReview{}, "verify")
	if len(samePhaseWorkerGap.Facts.Gaps) != 0 {
		t.Fatalf("same-phase worker_scope gap was not excluded: %+v", samePhaseWorkerGap.Facts.Gaps)
	}
	if samePhaseWorkerGap.Facts.Revision != base.Facts.Revision {
		t.Fatalf("same-phase worker_scope gap changed subject revision: %q != %q",
			samePhaseWorkerGap.Facts.Revision, base.Facts.Revision)
	}

	priorPhaseWorkerGap := Assign(Facts{
		Gaps: []Fact{{ID: "w-prior", Kind: FactWorkerScope, Subject: "worker-1", Phase: "implement"}},
	}, api.CoverageReview{}, "verify")
	if len(priorPhaseWorkerGap.Facts.Gaps) != 1 || priorPhaseWorkerGap.Facts.Gaps[0].ID != "w-prior" {
		t.Fatalf("prior-phase worker_scope gap lost from subsequent assignment: %+v", priorPhaseWorkerGap.Facts.Gaps)
	}
	if priorPhaseWorkerGap.Facts.Revision == base.Facts.Revision {
		t.Fatalf("prior-phase worker_scope gap did not change subject revision: %q", priorPhaseWorkerGap.Facts.Revision)
	}
}
