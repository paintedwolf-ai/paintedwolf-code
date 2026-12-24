package settings

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func TestRecordsApprovalRulesValidationAndEvaluation(t *testing.T) {
	valid := []ApprovalRule{
		{Category: ApprovalCategoryRecords, Pattern: "sandbox", Effect: ApprovalEffectDeny},
		{Category: ApprovalCategoryRecords, Pattern: "review", Effect: ApprovalEffectAsk},
	}
	if err := ValidatePolicyRules(valid); err != nil {
		t.Fatalf("ValidatePolicyRules valid records rules: %v", err)
	}
	if got := EvaluateRecordsRules(valid, recordrelations.SandboxKind); got != ApprovalEffectDeny {
		t.Fatalf("sandbox effect = %q, want deny", got)
	}
	if got := EvaluateRecordsRules(valid, recordrelations.ReviewKind); got != ApprovalEffectAsk {
		t.Fatalf("review effect = %q, want ask", got)
	}
	if got := EvaluateRecordsRules(valid, recordrelations.SessionKind); got != "" {
		t.Fatalf("session effect = %q, want empty", got)
	}
	// Deny wins over ask for the same kind.
	both := []ApprovalRule{
		{Category: ApprovalCategoryRecords, Pattern: "review", Effect: ApprovalEffectAsk},
		{Category: ApprovalCategoryRecords, Pattern: "review", Effect: ApprovalEffectDeny},
	}
	if got := EvaluateRecordsRules(both, recordrelations.ReviewKind); got != ApprovalEffectDeny {
		t.Fatalf("deny+ask effect = %q, want deny", got)
	}
	// Unknown 6th record kind must fail validation.
	invalid := []ApprovalRule{{Category: ApprovalCategoryRecords, Pattern: "custom_kind", Effect: ApprovalEffectDeny}}
	if err := ValidatePolicyRules(invalid); err == nil {
		t.Fatal("ValidatePolicyRules accepted unknown record kind")
	}

	// ruleMatches evaluates records rules against ApprovalCategoryRecords actions only.
	recRule := ApprovalRule{Category: ApprovalCategoryRecords, Pattern: "sandbox", Effect: ApprovalEffectDeny}
	matchAction := hitl.ProposedAction{Resources: hitl.ActionResources{ApprovalCategory: string(ApprovalCategoryRecords), ApprovalSubject: "sandbox"}}
	if !ruleMatches(recRule, matchAction) {
		t.Fatal("ruleMatches did not match sandbox records action")
	}
	otherCat := hitl.ProposedAction{Resources: hitl.ActionResources{ApprovalCategory: string(ApprovalCategoryTool), ApprovalSubject: "sandbox"}}
	if ruleMatches(recRule, otherCat) {
		t.Fatal("ruleMatches matched non-records category")
	}
	badKind := hitl.ProposedAction{Resources: hitl.ActionResources{ApprovalCategory: string(ApprovalCategoryRecords), ApprovalSubject: "not_a_kind"}}
	if ruleMatches(recRule, badKind) {
		t.Fatal("ruleMatches matched invalid records kind")
	}
	otherKind := hitl.ProposedAction{Resources: hitl.ActionResources{ApprovalCategory: string(ApprovalCategoryRecords), ApprovalSubject: "session"}}
	if ruleMatches(recRule, otherKind) {
		t.Fatal("ruleMatches matched different records kind")
	}
}

func TestCoordinationRecordsRuleMayOnlyBeDeny(t *testing.T) {
	// deny on coordination is valid.
	denyRules := []ApprovalRule{{Category: ApprovalCategoryRecords, Pattern: "coordination", Effect: ApprovalEffectDeny}}
	if err := ValidatePolicyRules(denyRules); err != nil {
		t.Fatalf("ValidatePolicyRules refused coordination deny: %v", err)
	}
	if got := EvaluateRecordsRules(denyRules, recordrelations.CoordinationKind); got != ApprovalEffectDeny {
		t.Fatalf("EvaluateRecordsRules(coordination deny) = %q, want deny", got)
	}

	// ask on coordination is refused with a typed configuration error.
	askRules := []ApprovalRule{{Category: ApprovalCategoryRecords, Pattern: "coordination", Effect: ApprovalEffectAsk}}
	err := ValidatePolicyRules(askRules)
	if err == nil {
		t.Fatal("ValidatePolicyRules accepted ask rule on coordination")
	}
	if !errors.Is(err, ErrCoordinationRecordsAskForbidden) {
		t.Fatalf("ValidatePolicyRules error = %v, want ErrCoordinationRecordsAskForbidden", err)
	}
	var cfgErr *RecordsRuleConfigError
	if !errors.As(err, &cfgErr) || cfgErr.Kind != recordrelations.CoordinationKind || cfgErr.Effect != ApprovalEffectAsk {
		t.Fatalf("RecordsRuleConfigError = %+v, want coordination/ask", cfgErr)
	}

	// Device approval store refuses ask on coordination at load.
	storePath := filepath.Join(t.TempDir(), "approvals.yaml")
	askYAML := "rules:\n  - category: records\n    pattern: coordination\n    effect: ask\n"
	if wErr := os.WriteFile(storePath, []byte(askYAML), 0o600); wErr != nil {
		t.Fatalf("write approvals.yaml: %v", wErr)
	}
	if _, loadErr := NewApprovalStoreAt(storePath); !errors.Is(loadErr, ErrCoordinationRecordsAskForbidden) {
		t.Fatalf("NewApprovalStoreAt(coordination ask) = %v, want ErrCoordinationRecordsAskForbidden", loadErr)
	}

	// Project approvals.yaml refuses ask on coordination as invalid_entry.
	projDir := t.TempDir()
	projFile := projectApprovalsPath(projDir)
	if mkErr := os.MkdirAll(filepath.Dir(projFile), 0o755); mkErr != nil {
		t.Fatalf("mkdir project overlay: %v", mkErr)
	}
	if wErr := os.WriteFile(projFile, []byte(askYAML), 0o600); wErr != nil {
		t.Fatalf("write project approvals.yaml: %v", wErr)
	}
	proj := readProjectApprovals(projDir)
	if len(proj.Config.Rules) != 0 {
		t.Fatalf("project approvals admitted coordination ask rule: %+v", proj.Config.Rules)
	}
	if len(proj.Rejected) != 1 || proj.Rejected[0].Code != ProjectApprovalsInvalidEntry {
		t.Fatalf("project approvals rejections = %+v, want 1 invalid_entry", proj.Rejected)
	}
}
