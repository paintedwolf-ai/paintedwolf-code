package settings

import (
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

func TestCoordinationRecordsRuleSupportsDenyAndAsk(t *testing.T) {
	// deny on coordination is valid.
	denyRules := []ApprovalRule{{Category: ApprovalCategoryRecords, Pattern: "coordination", Effect: ApprovalEffectDeny}}
	if err := ValidatePolicyRules(denyRules); err != nil {
		t.Fatalf("ValidatePolicyRules refused coordination deny: %v", err)
	}
	if got := EvaluateRecordsRules(denyRules, recordrelations.CoordinationKind); got != ApprovalEffectDeny {
		t.Fatalf("EvaluateRecordsRules(coordination deny) = %q, want deny", got)
	}

	// ask on coordination is valid like every other record kind.
	askRules := []ApprovalRule{{Category: ApprovalCategoryRecords, Pattern: "coordination", Effect: ApprovalEffectAsk}}
	if err := ValidatePolicyRules(askRules); err != nil {
		t.Fatalf("ValidatePolicyRules refused coordination ask: %v", err)
	}
	if got := EvaluateRecordsRules(askRules, recordrelations.CoordinationKind); got != ApprovalEffectAsk {
		t.Fatalf("EvaluateRecordsRules(coordination ask) = %q, want ask", got)
	}

	// Device approval store loads ask on coordination cleanly and evaluates to ask.
	storePath := filepath.Join(t.TempDir(), "approvals.yaml")
	askYAML := "rules:\n  - category: records\n    pattern: coordination\n    effect: ask\n"
	if wErr := os.WriteFile(storePath, []byte(askYAML), 0o600); wErr != nil {
		t.Fatalf("write approvals.yaml: %v", wErr)
	}
	store, loadErr := NewApprovalStoreAt(storePath)
	if loadErr != nil {
		t.Fatalf("NewApprovalStoreAt(coordination ask) = %v, want nil", loadErr)
	}
	if got := EvaluateRecordsRules(store.GlobalRules(), recordrelations.CoordinationKind); got != ApprovalEffectAsk {
		t.Fatalf("loaded device store coordination effect = %q, want ask", got)
	}
	gate := NewRuleApprovalGate(store, emptySources())
	res, evalErr := gate.Evaluate(t.Context(), hitl.ProposedAction{
		Resources: hitl.ActionResources{
			ApprovalCategory: string(ApprovalCategoryRecords),
			ApprovalSubject:  string(recordrelations.CoordinationKind),
		},
	})
	if evalErr != nil {
		t.Fatalf("gate.Evaluate(coordination ask) = %v", evalErr)
	}
	if res == nil || !res.Required() || res.Denied {
		t.Fatalf("gate.Evaluate(coordination ask) = %+v, want ask required and not denied", res)
	}
	for _, tool := range []string{"task", "instruct_worker"} {
		toolRes, toolErr := gate.Evaluate(t.Context(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: tool},
		})
		if toolErr != nil {
			t.Fatalf("gate.Evaluate(%s under coordination ask) = %v", tool, toolErr)
		}
		if toolRes == nil || !toolRes.Required() || toolRes.Denied {
			t.Fatalf("gate.Evaluate(%s under coordination ask) = %+v, want ask required and not denied", tool, toolRes)
		}
	}

	// Project approvals.yaml admits ask on coordination with no rejections.
	projDir := t.TempDir()
	projFile := projectApprovalsPath(projDir)
	if mkErr := os.MkdirAll(filepath.Dir(projFile), 0o755); mkErr != nil {
		t.Fatalf("mkdir project overlay: %v", mkErr)
	}
	if wErr := os.WriteFile(projFile, []byte(askYAML), 0o600); wErr != nil {
		t.Fatalf("write project approvals.yaml: %v", wErr)
	}
	proj := readProjectApprovals(projDir)
	if len(proj.Rejected) != 0 {
		t.Fatalf("project approvals rejected coordination ask: %+v", proj.Rejected)
	}
	if got := EvaluateRecordsRules(proj.Config.Rules, recordrelations.CoordinationKind); got != ApprovalEffectAsk {
		t.Fatalf("project approvals coordination effect = %q, want ask", got)
	}
}
