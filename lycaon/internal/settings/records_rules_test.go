package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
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

// Every record kind takes both effects, from the device's file and the
// project's alike.
func TestEveryRecordKindTakesAskAndDeny(t *testing.T) {
	for _, kind := range recordrelations.Kinds() {
		for _, effect := range []ApprovalEffect{ApprovalEffectAsk, ApprovalEffectDeny} {
			body := "rules:\n  - category: records\n    pattern: " + string(kind) + "\n    effect: " + string(effect) + "\n"
			device := filepath.Join(t.TempDir(), "approvals.yaml")
			testutil.FailErr(t, "write device rules", os.WriteFile(device, []byte(body), 0o600))
			store, err := NewApprovalStoreAt(device)
			testutil.FailErr(t, "load device rules for "+string(kind)+" "+string(effect), err)
			if got := EvaluateRecordsRules(store.EffectiveConfig(ProjectRef{}).Rules, kind); got != effect {
				t.Errorf("device rule on %s = %q, want %q", kind, got, effect)
			}

			project := t.TempDir()
			file := projectApprovalsPath(project)
			testutil.FailErr(t, "create project overlay", os.MkdirAll(filepath.Dir(file), 0o755))
			testutil.FailErr(t, "write project rules", os.WriteFile(file, []byte(body), 0o600))
			read := readProjectApprovals(project)
			if got := EvaluateRecordsRules(read.Config.Rules, kind); got != effect || len(read.Rejected) != 0 {
				t.Errorf("project rule on %s = %q, rejected %+v, want %q", kind, got, read.Rejected, effect)
			}
		}
	}
}
