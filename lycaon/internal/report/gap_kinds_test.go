package report

import "testing"

// Every declared gap kind lowers completeness, and is listed, by its effect;
// an undeclared kind leaves the report incomplete.
func TestEveryGapKindFollowsItsDeclaredEffect(t *testing.T) {
	want := map[gapEffect]string{
		gapLeavesIncomplete: CompletenessIncomplete,
		gapNeedsAssessment:  CompletenessIncomplete,
		gapLeavesMostly:     CompletenessMostly,
		gapDisclosedOnly:    CompletenessComplete,
	}
	seen := map[string]bool{}
	for _, spec := range append(gapKinds, gapKindSpec{Kind: "undeclared", Effect: gapLeavesIncomplete}) {
		if seen[spec.Kind] {
			t.Fatalf("gap kind %s is declared twice", spec.Kind)
		}
		seen[spec.Kind] = true
		gap := ReportGap{Kind: spec.Kind, Count: 1, Of: 2, Names: []string{"area"}, Detail: 1, DetailFiles: 1}
		if got := (ReportInput{Gaps: []ReportGap{gap}}).Completeness(); got != want[spec.Effect] {
			t.Errorf("%s completeness = %s, want %s", spec.Kind, got, want[spec.Effect])
		}
		if got := (ReportInput{Gaps: []ReportGap{{Kind: spec.Kind}}}).Completeness(); got != CompletenessComplete {
			t.Errorf("%s with no count completeness = %s", spec.Kind, got)
		}
		input := ReportInput{Gaps: []ReportGap{gap}}
		disclosed := len(scannerLimitItems(input)) > 0
		if disclosed != (spec.Effect == gapDisclosedOnly) {
			t.Errorf("%s scanner limit listed = %v", spec.Kind, disclosed)
		}
		if spec.Effect == gapDisclosedOnly && len(notCoveredItems(input)) > 0 {
			t.Errorf("%s is a disclosed limit but was listed as not covered", spec.Kind)
		}
	}
}
