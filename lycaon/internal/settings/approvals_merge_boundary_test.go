package settings

import "testing"

func TestMergeProjectApprovalRulesRefusesUnknownAndProtectsDeny(t *testing.T) {
	t.Parallel()

	base := []ApprovalRule{
		{Category: ApprovalCategoryCommand, Pattern: "rm -rf *", Effect: ApprovalEffectDeny},
		{Category: ApprovalCategoryCommand, Pattern: "git push *", Effect: ApprovalEffectAsk},
	}
	projectOverlay := []ApprovalRule{
		// Invalid overlay effects must never displace deny or ask, nor be admitted.
		{Category: ApprovalCategoryCommand, Pattern: "rm -rf *", Effect: ApprovalEffect("allow")},
		{Category: ApprovalCategoryCommand, Pattern: "git push *", Effect: ApprovalEffect("unknown_effect")},
		{Category: ApprovalCategoryCommand, Pattern: "curl *", Effect: ApprovalEffect("bogus")},
		{Category: ApprovalCategoryCommand, Pattern: "wget *", Effect: ApprovalEffect("")},
		// Valid tightening (ask -> deny) must apply; weakening (deny -> ask) must not.
		{Category: ApprovalCategoryCommand, Pattern: "git push *", Effect: ApprovalEffectDeny},
		{Category: ApprovalCategoryCommand, Pattern: "rm -rf *", Effect: ApprovalEffectAsk},
	}

	merged := mergeProjectApprovalRules(base, projectOverlay)
	byPattern := make(map[string]ApprovalEffect, len(merged))
	for _, r := range merged {
		byPattern[r.Pattern] = r.Effect
	}
	if got := byPattern["rm -rf *"]; got != ApprovalEffectDeny {
		t.Fatalf("rm -rf * effect = %q, want deny (invalid/weaker overlay must not displace deny)", got)
	}
	if got := byPattern["git push *"]; got != ApprovalEffectDeny {
		t.Fatalf("git push * effect = %q, want deny (valid tightening must apply)", got)
	}
	if _, ok := byPattern["curl *"]; ok {
		t.Fatalf("invalid project rule curl * was admitted with effect %q", byPattern["curl *"])
	}
	if _, ok := byPattern["wget *"]; ok {
		t.Fatalf("empty-effect project rule wget * was admitted")
	}
}
