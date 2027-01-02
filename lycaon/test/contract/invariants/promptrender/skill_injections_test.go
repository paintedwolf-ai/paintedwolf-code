package promptrender

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestStockSkillAuditReachesToolEventSteps(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s, err := LoadStock(t.Context())
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	audit, err := AuditStockSkillSurfaces(t.Context(), s, hoststate.NewRenderCache())
	if err != nil {
		t.Fatalf("AuditStockSkillSurfaces: %v", err)
	}
	if len(audit.Violations) > 0 {
		t.Fatalf("skill audit violations: %v", audit.Violations)
	}
	if audit.ToolEventChecks == 0 {
		t.Fatalf("expected skill audit to exercise tool-event lifecycle steps, got ToolEventChecks=0 (PreloadProcedureChecks=%d)", audit.PreloadProcedureChecks)
	}
}
