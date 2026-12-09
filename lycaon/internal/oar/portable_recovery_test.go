package oar

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPortableRecoveryRulesRequireSettlementAndQualifiedTier(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rules, err := loader.LoadDir(hintsDir(t))
	testutil.FailErr(t, "rules", err)
	pipeline := NewGuardPipeline(rules, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorContentOutput)
	for _, tc := range []struct {
		tier, tool, stage, code string
		withheld                bool
	}{
		{"stock_gemma4_12b", "command", "plan", "PORTABLE_RECOVERY_PLAN", true},
		{"stock_gemma4_12b", "python", "act", "PORTABLE_RECOVERY_ACT", true},
		{"other", "command", "plan", "", true}, {"stock_gemma4_12b", "command", "plan", "", false},
		{"stock_gemma4_12b", "write", "plan", "", true},
	} {
		gc := NewGuardContext()
		gc.SetContentObservation(ContentObservation{PortableRecovery: &PortableRecoveryObservation{ModelTier: tc.tier, Tool: tc.tool, Stage: tc.stage, NoCallsReleased: tc.withheld}})
		result, err := pipeline.EvaluateBlock(t.Context(), AnchorContentOutput, gc)
		testutil.FailErr(t, "evaluate", err)
		if tc.code == "" {
			if result.Decision != nil {
				t.Fatalf("unexpected rule %+v for %+v", result.Decision, tc)
			}
			continue
		}
		if !result.Enforced || result.Decision == nil || result.Decision.Code.String() != tc.code {
			t.Errorf("decision %+v for %+v", result, tc)
		}
	}
}
