package report

import (
	"strings"
	"testing"
)

// Every host-produced gap kind is registered, lowers completeness by its
// declared effect, and renders an explanation; an undeclared kind still leaves
// the report incomplete.
func TestEveryGapKindFollowsItsDeclaredEffect(t *testing.T) {
	want := map[gapEffect]string{
		gapLeavesIncomplete: CompletenessIncomplete,
		gapNeedsAssessment:  CompletenessIncomplete,
		gapLeavesMostly:     CompletenessMostly,
		gapDisclosedOnly:    CompletenessComplete,
	}
	hostProduced := []string{
		GapInventoryUnaccounted,
		GapCoverageUnreviewed,
		GapClaimsOpen,
		GapLegsUnfinished,
		GapScansFailed,
		GapLegsPartial,
		GapWorkersPartial,
		GapScansMoved,
		GapScansStanding,
	}

	declared := map[string]bool{}
	for _, spec := range gapKinds {
		if declared[spec.Kind] {
			t.Fatalf("gap kind %s is declared twice", spec.Kind)
		}
		declared[spec.Kind] = true
	}
	for _, kind := range hostProduced {
		if !declared[kind] {
			t.Fatalf("host-produced gap kind %s is missing from gapKinds", kind)
		}
	}

	for _, spec := range append(gapKinds, gapKindSpec{Kind: "undeclared", Effect: gapLeavesIncomplete}) {
		gap := ReportGap{Kind: spec.Kind, Count: 1, Of: 2, Names: []string{"area"}, Detail: 1, DetailFiles: 1}
		input := ReportInput{Gaps: []ReportGap{gap}}
		if got := input.Completeness(); got != want[spec.Effect] {
			t.Errorf("%s completeness = %s, want %s", spec.Kind, got, want[spec.Effect])
		}
		zeroInput := ReportInput{Gaps: []ReportGap{{Kind: spec.Kind}}}
		if got := zeroInput.Completeness(); got != CompletenessComplete {
			t.Errorf("%s with no count completeness = %s", spec.Kind, got)
		}
		if len(notCoveredItems(zeroInput)) != 0 || len(scannerLimitItems(zeroInput)) != 0 {
			t.Errorf("%s with no count rendered unexpected gap items", spec.Kind)
		}
		limits := scannerLimitItems(input)
		notCovered := notCoveredItems(input)
		if spec.Effect == gapDisclosedOnly {
			if len(limits) != 1 || strings.TrimSpace(limits[0]) == "" {
				t.Errorf("%s scanner limit items = %v, want 1 non-empty item", spec.Kind, limits)
			}
			if len(notCovered) != 0 {
				t.Errorf("%s is a disclosed limit but was listed as not covered: %v", spec.Kind, notCovered)
			}
			continue
		}
		if len(limits) != 0 {
			t.Errorf("%s unexpectedly listed as scanner limit: %v", spec.Kind, limits)
		}
		if declared[spec.Kind] {
			if len(notCovered) != 1 || strings.TrimSpace(notCovered[0]) == "" {
				t.Errorf("%s not-covered items = %v, want 1 non-empty explanation", spec.Kind, notCovered)
			}
			if reason := completenessReason(input, input.Completeness()); strings.TrimSpace(reason) == "" {
				t.Errorf("%s produced empty completeness reason", spec.Kind)
			}
		}
	}
}
