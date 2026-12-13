package findings

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestCountAndStatisticsMapEmptyLevelToUnknownAndFailClosed(t *testing.T) {
	findings := []api.SecurityFinding{
		{RuleID: "r1", Level: api.FindingLevelHigh},
		{RuleID: "r2", Level: ""},
	}
	counts := CountFindingsByLevel(findings)
	if counts[string(api.FindingLevelHigh)] != 1 || counts[string(api.FindingLevelUnknown)] != 1 || counts[string(api.FindingLevelInfo)] != 0 {
		t.Fatalf("counts = %+v, want high=1 unknown=1 info=0", counts)
	}
	stats := BuildSarifStatistics(findings)
	byLevel, _ := stats["by_level"].(map[string]int)
	if byLevel[string(api.FindingLevelHigh)] != 1 || byLevel[string(api.FindingLevelUnknown)] != 1 {
		t.Fatalf("by_level = %+v, want high=1 unknown=1", byLevel)
	}

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic on unknown vocab value", name)
			}
		}()
		fn()
	}
	assertPanics("CountFindingsByLevel", func() {
		CountFindingsByLevel([]api.SecurityFinding{{RuleID: "r3", Level: api.FindingLevel("bogus")}})
	})
	assertPanics("BuildSarifStatistics", func() {
		BuildSarifStatistics([]api.SecurityFinding{{RuleID: "r3", Level: api.FindingLevel("bogus")}})
	})
	assertPanics("BuildSecurityFinding", func() {
		BuildSecurityFinding(FindingBuildOpts{DriverID: "sast", RuleID: "r3", Kind: api.FindingKind("bogus")})
	})
}
