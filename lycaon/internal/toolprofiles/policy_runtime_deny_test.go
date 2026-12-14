package toolprofiles_test

import (
	"context"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProfilePolicyEngineRuntimeDenyWebSearch(t *testing.T) {
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
		ID:    "implement",
		Tools: map[string]bool{"web_search": true, "fetch_url": true},
	}})
	policy := toolprofiles.NewProfilePolicyEngine(boundary)
	policy.SetRuntimeToolDeny(func(toolName string) bool {
		return toolName == "web_search" || toolName == "fetch_url"
	})
	decision, err := policy.Evaluate(context.Background(), platform.PolicyContext{
		ProfileID: "implement",
		ToolName:  "web_search",
	})
	testutil.FailErr(t, "policy.Evaluate failed", err)
	if !decision.Blocked {
		t.Fatalf("decision = %+v", decision)
	}
	fetchDecision, err := policy.Evaluate(context.Background(), platform.PolicyContext{
		ProfileID: "implement",
		ToolName:  "fetch_url",
	})
	testutil.FailErr(t, "policy.Evaluate failed", err)
	if !fetchDecision.Blocked {
		t.Fatalf("fetch_url decision = %+v", fetchDecision)
	}
}

func TestProfilePolicyEngineRecallBoundaryDelegationAndFallbacks(t *testing.T) {
	ctx := context.Background()

	var nilPolicy *toolprofiles.ProfilePolicyEngine
	if nilPolicy.RecallRecordOnly(ctx, "any") {
		t.Fatal("nil policy RecallRecordOnly = true, want false")
	}
	if grants, denies, recordOnly, recallDenied := nilPolicy.RecallViewPolicy(ctx, "any"); grants != nil || denies != nil || recordOnly || recallDenied {
		t.Fatalf("nil policy RecallViewPolicy = (%v, %v, %t, %t), want zero values", grants, denies, recordOnly, recallDenied)
	}

	barePolicy := toolprofiles.NewProfilePolicyEngine(nil)
	if barePolicy.RecallRecordOnly(ctx, "any") {
		t.Fatal("nil-boundary policy RecallRecordOnly = true, want false")
	}
	if grants, denies, recordOnly, recallDenied := barePolicy.RecallViewPolicy(ctx, "any"); grants != nil || denies != nil || recordOnly || recallDenied {
		t.Fatalf("nil-boundary policy RecallViewPolicy = (%v, %v, %t, %t), want zero values", grants, denies, recordOnly, recallDenied)
	}

	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{
			ID:               "record-only",
			Tools:            map[string]bool{"recall": true},
			RecallViewGrants: map[string]bool{"source.history": true},
			RecallRecordOnly: true,
		},
		{
			ID:        "denied",
			DenyTools: []string{"recall"},
		},
	})
	policy := toolprofiles.NewProfilePolicyEngine(boundary)
	if !policy.RecallRecordOnly(ctx, "record-only") {
		t.Fatal("record-only RecallRecordOnly = false, want true")
	}
	grants, denies, recordOnly, recallDenied := policy.RecallViewPolicy(ctx, "record-only")
	if !grants["source.history"] || len(denies) != 0 || !recordOnly || recallDenied {
		t.Fatalf("record-only RecallViewPolicy = (%v, %v, %t, %t), want source.history grant + recordOnly", grants, denies, recordOnly, recallDenied)
	}
	_, _, _, recallDenied = policy.RecallViewPolicy(ctx, "denied")
	if !recallDenied {
		t.Fatal("denied profile RecallViewPolicy recallDenied = false, want true")
	}
}
