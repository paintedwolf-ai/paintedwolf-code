package findings

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestCountAndStatisticsRepresentEmptyAndUnknownLevelsExplicitly(t *testing.T) {
	empty := CountFindingsByLevel(nil)
	for _, level := range api.AllFindingLevelValues() {
		n, present := empty[string(level)]
		if present != (level != api.FindingLevelUnknown) || n != 0 {
			t.Fatalf("empty counts for %q: %v", level, empty)
		}
		got := CountFindingsByLevel([]api.SecurityFinding{{Level: level}})
		if got[string(level)] != 1 {
			t.Fatalf("counts for %q: %v", level, got)
		}
	}
	findings := []api.SecurityFinding{
		{RuleID: "r1", Level: api.FindingLevelHigh},
		{RuleID: "r2", Level: ""},
		{RuleID: "r3", Level: api.FindingLevel("unrecognized")},
	}
	counts := CountFindingsByLevel(findings)
	if counts[string(api.FindingLevelHigh)] != 1 || counts[string(api.FindingLevelUnknown)] != 2 || counts[string(api.FindingLevelInfo)] != 0 {
		t.Fatalf("counts = %+v, want high=1 unknown=2 info=0", counts)
	}
	stats := BuildSarifStatistics(findings)
	byLevel, _ := stats["by_level"].(map[string]int)
	if byLevel[string(api.FindingLevelHigh)] != 1 || byLevel[string(api.FindingLevelUnknown)] != 2 {
		t.Fatalf("by_level = %+v, want high=1 unknown=2", byLevel)
	}

	built := BuildSecurityFinding(FindingBuildOpts{
		DriverID: "sast",
		RuleID:   "r4",
		Kind:     api.FindingKind("unrecognized"),
	})
	if built.Properties == nil || built.Properties.Lycaon == nil || built.Properties.Lycaon.Kind != api.FindingKind("unrecognized") {
		t.Fatalf("BuildSecurityFinding mutated unrecognized kind: %+v", built.Properties)
	}
}
