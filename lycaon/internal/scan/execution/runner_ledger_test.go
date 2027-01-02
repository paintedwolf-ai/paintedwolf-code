package execution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"

	scanbase "github.com/lycaon/lycaon/internal/scan"

	"github.com/lycaon/lycaon/pkg/api"
)

// A path scan only misses findings in the paths it named.
func TestDiffAgainstOpenScopesAbsenceToScannedPaths(t *testing.T) {
	held := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	elsewhere := findingstest.Finding("rule-b", api.FindingLevelHigh, "b", "b.go", 1)
	open := map[string]api.SecurityFinding{
		scanbase.FindingIdentity(held):      held,
		scanbase.FindingIdentity(elsewhere): elsewhere,
	}

	introduced, missing := diffAgainstOpen(open, nil, []string{"a.go"})
	if len(introduced) != 0 {
		t.Fatalf("introduced = %d, want 0", len(introduced))
	}
	if len(missing) != 1 || missing[0].RuleID != "rule-a" {
		t.Fatalf("missing = %+v, want only the finding under the scanned path", missing)
	}

	_, fullMissing := diffAgainstOpen(open, nil, nil)
	if len(fullMissing) != 2 {
		t.Fatalf("a full pass misses %d, want both", len(fullMissing))
	}
}
