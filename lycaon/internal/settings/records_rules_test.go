package settings

import (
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
	matchAction := hitl.ProposedAction{Resources: hitl.ProposedResources{ApprovalCategory: string(ApprovalCategoryRecords), ApprovalSubject: "sandbox"}}
	if !ruleMatches(recRule, matchAction) {
		t.Fatal("ruleMatches did not match sandbox records action")
	}
	otherCat := hitl.ProposedAction{Resources: hitl.ProposedResources{ApprovalCategory: string(ApprovalCategoryTool), ApprovalSubject: "sandbox"}}
	if ruleMatches(recRule, otherCat) {
		t.Fatal("ruleMatches matched non-records category")
	}
	badKind := hitl.ProposedAction{Resources: hitl.ProposedResources{ApprovalCategory: string(ApprovalCategoryRecords), ApprovalSubject: "not_a_kind"}}
	if ruleMatches(recRule, badKind) {
		t.Fatal("ruleMatches matched invalid records kind")
	}
	otherKind := hitl.ProposedAction{Resources: hitl.ProposedResources{ApprovalCategory: string(ApprovalCategoryRecords), ApprovalSubject: "session"}}
	if ruleMatches(recRule, otherKind) {
		t.Fatal("ruleMatches matched different records kind")
	}
}
