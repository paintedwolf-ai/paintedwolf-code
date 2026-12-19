package toolprofiles_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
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

	outputBoundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{
			ID:               "output-record-only",
			Tools:            map[string]bool{"recall": true},
			RecallViewGrants: map[string]bool{"job.output": true, "terminal.output": true},
			RecallRecordOnly: true,
		},
	})
	outputPolicy := toolprofiles.NewProfilePolicyEngine(outputBoundary)
	outputPolicy.SetRuntimeToolDeny(func(toolName string) bool {
		return toolName == "command_output"
	})
	grants, denies, recordOnly, recallDenied = outputPolicy.RecallViewPolicy(ctx, "output-record-only")
	if grants["job.output"] || !grants["terminal.output"] || !denies["job.output"] || !recordOnly || recallDenied {
		t.Fatalf("partial output runtime deny = (%v, %v, %t, %t), want job.output denied, terminal.output kept, recordOnly=true, recallDenied=false",
			grants, denies, recordOnly, recallDenied)
	}
	// Denying the last remaining grant on a record-only profile must keep
	// recordOnly=true and set recallDenied=true (never widening to generic recall).
	outputPolicy.SetRuntimeToolDeny(func(toolName string) bool {
		return toolName == "command_output" || toolName == "terminal_read"
	})
	grants, denies, recordOnly, recallDenied = outputPolicy.RecallViewPolicy(ctx, "output-record-only")
	if len(grants) != 0 || !denies["job.output"] || !denies["terminal.output"] || !recordOnly || !recallDenied {
		t.Fatalf("all-output runtime deny on record-only = (%v, %v, %t, %t), want empty grants, both denied, recordOnly=true, recallDenied=true",
			grants, denies, recordOnly, recallDenied)
	}
}

func TestProfilePolicyEngineRuntimeDenyMixedScanAndOutputViews(t *testing.T) {
	ctx := context.Background()

	mixedGrants := map[string]bool{"job.output": true, "scan.findings": true}
	mixedDenies := map[string]bool{}
	genericGrants := map[string]bool{"job.output": true, "scan.findings": true}
	genericDenies := map[string]bool{}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{
			ID:               "mixed-record-only",
			Tools:            map[string]bool{"recall": true},
			RecallViewGrants: mixedGrants,
			RecallViewDenies: mixedDenies,
			RecallRecordOnly: true,
		},
		{
			ID:               "mixed-generic",
			Tools:            map[string]bool{"recall": true},
			RecallViewGrants: genericGrants,
			RecallViewDenies: genericDenies,
		},
	})
	policy := toolprofiles.NewProfilePolicyEngine(boundary)

	jobArgs := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "j1", "cursor": 0}}}
	scanArgs := map[string]any{"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{"s1"}}}}
	queryArgs := map[string]any{"query": "recent"}

	// 1. Mixed record-only: denying command_output keeps scan.findings while
	// blocking job.output and generic recall.
	policy.SetRuntimeToolDeny(func(toolName string) bool { return toolName == "command_output" })
	grants, denies, recordOnly, recallDenied := policy.RecallViewPolicy(ctx, "mixed-record-only")
	if grants["job.output"] || !grants["scan.findings"] || !denies["job.output"] || !recordOnly || recallDenied {
		t.Fatalf("mixed record-only partial deny = (%v, %v, %t, %t)", grants, denies, recordOnly, recallDenied)
	}
	if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-record-only", ToolName: "recall", ToolArgs: jobArgs}); err != nil || !d.Blocked {
		t.Fatalf("expected job.output blocked, got (%+v, %v)", d, err)
	}
	if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-record-only", ToolName: "recall", ToolArgs: scanArgs}); err != nil || !d.Allowed {
		t.Fatalf("expected scan.findings allowed, got (%+v, %v)", d, err)
	}
	if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-record-only", ToolName: "recall", ToolArgs: queryArgs}); err != nil || !d.Blocked {
		t.Fatalf("expected generic query blocked on record-only, got (%+v, %v)", d, err)
	}

	// 2. Mixed record-only: denying both command_output and scan_query removes
	// the last grant so recallDenied=true without widening to generic recall.
	policy.SetRuntimeToolDeny(func(toolName string) bool { return toolName == "command_output" || toolName == "scan_query" })
	grants, denies, recordOnly, recallDenied = policy.RecallViewPolicy(ctx, "mixed-record-only")
	if len(grants) != 0 || !denies["job.output"] || !denies["scan.findings"] || !recordOnly || !recallDenied {
		t.Fatalf("mixed record-only all-denied = (%v, %v, %t, %t)", grants, denies, recordOnly, recallDenied)
	}
	for label, args := range map[string]map[string]any{"job": jobArgs, "scan": scanArgs, "query": queryArgs} {
		if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-record-only", ToolName: "recall", ToolArgs: args}); err != nil || !d.Blocked {
			t.Fatalf("all-denied record-only %s = (%+v, %v), want blocked", label, d, err)
		}
	}

	// 3. Generic recall with one runtime-denied view blocks only that view
	// while preserving generic recall and other views.
	policy.SetRuntimeToolDeny(func(toolName string) bool { return toolName == "scan_query" })
	grants, denies, recordOnly, recallDenied = policy.RecallViewPolicy(ctx, "mixed-generic")
	if !grants["job.output"] || grants["scan.findings"] || !denies["scan.findings"] || recordOnly || recallDenied {
		t.Fatalf("generic one-view-denied = (%v, %v, %t, %t)", grants, denies, recordOnly, recallDenied)
	}
	if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-generic", ToolName: "recall", ToolArgs: scanArgs}); err != nil || !d.Blocked {
		t.Fatalf("expected scan.findings blocked on generic profile, got (%+v, %v)", d, err)
	}
	if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-generic", ToolName: "recall", ToolArgs: jobArgs}); err != nil || !d.Allowed {
		t.Fatalf("expected job.output allowed on generic profile, got (%+v, %v)", d, err)
	}
	if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-generic", ToolName: "recall", ToolArgs: queryArgs}); err != nil || !d.Allowed {
		t.Fatalf("expected generic query allowed, got (%+v, %v)", d, err)
	}

	// 4. Whole-recall runtime denial blocks generic and all views.
	policy.SetRuntimeToolDeny(func(toolName string) bool { return toolName == "recall" })
	grants, _, _, recallDenied = policy.RecallViewPolicy(ctx, "mixed-generic")
	if len(grants) != 0 || !recallDenied {
		t.Fatalf("whole-recall runtime deny = (%v, %t), want empty grants + recallDenied=true", grants, recallDenied)
	}
	for label, args := range map[string]map[string]any{"job": jobArgs, "scan": scanArgs, "query": queryArgs} {
		if d, err := policy.Evaluate(ctx, platform.PolicyContext{ProfileID: "mixed-generic", ToolName: "recall", ToolArgs: args}); err != nil || !d.Blocked {
			t.Fatalf("whole-recall deny %s = (%+v, %v), want blocked", label, d, err)
		}
	}

	// 5. Source profile maps were never mutated by any runtime denial evaluation.
	if !mixedGrants["job.output"] || !mixedGrants["scan.findings"] || len(mixedDenies) != 0 ||
		!genericGrants["job.output"] || !genericGrants["scan.findings"] || len(genericDenies) != 0 {
		t.Fatalf("source profile maps mutated: mixed=(%v,%v) generic=(%v,%v)",
			mixedGrants, mixedDenies, genericGrants, genericDenies)
	}
}

func TestLegacyRecallCompatibilityMatchesBuiltinContracts(t *testing.T) {
	ctx := context.Background()
	contracts := toolcontract.BuiltinRecallViewContracts()
	knownOps := sandbox.KnownRecallViewOperations()
	if len(contracts) != 11 {
		t.Fatalf("BuiltinRecallViewContracts count = %d, want 11", len(contracts))
	}
	if len(knownOps) != len(contracts) {
		t.Fatalf("KnownRecallViewOperations count = %d, want %d (%v)", len(knownOps), len(contracts), knownOps)
	}
	for _, vc := range contracts {
		if knownOps[vc.Name] != vc.Operation {
			t.Fatalf("KnownRecallViewOperations[%q] = %q, want %q", vc.Name, knownOps[vc.Name], vc.Operation)
		}
		// Legacy grant translation: granting the retired operation grants only
		// its view in record-only mode.
		grantYAML := fmt.Sprintf("id: legacy_grant_%s\ntools:\n  %s: true\n", vc.Operation, vc.Operation)
		grantProf, err := sandbox.ParseToolProfile([]byte(grantYAML), sandbox.PathScopeRegistry{})
		testutil.FailErr(t, "ParseToolProfile grant "+vc.Operation, err)
		grantEngine := toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{grantProf}))
		grants, denies, recordOnly, recallDenied := grantEngine.RecallViewPolicy(ctx, grantProf.ID)
		if !grants[vc.Name] || len(grants) != 1 || len(denies) != 0 || !recordOnly || recallDenied {
			t.Fatalf("legacy grant %s -> (%v, %v, %t, %t), want single grant %q recordOnly=true recallDenied=false",
				vc.Operation, grants, denies, recordOnly, recallDenied, vc.Name)
		}
		// Legacy deny translation: denying the retired operation blocks its
		// view via policy and execution.
		denyYAML := fmt.Sprintf("id: legacy_deny_%s\ntools:\n  recall: sticky\nrecall_views: [%s]\ndeny_tools: [%s]\n", vc.Operation, vc.Name, vc.Operation)
		denyProf, err := sandbox.ParseToolProfile([]byte(denyYAML), sandbox.PathScopeRegistry{})
		testutil.FailErr(t, "ParseToolProfile deny "+vc.Operation, err)
		denyEngine := toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{denyProf}))
		grants, denies, recordOnly, recallDenied = denyEngine.RecallViewPolicy(ctx, denyProf.ID)
		if grants[vc.Name] || !denies[vc.Name] || recordOnly || recallDenied {
			t.Fatalf("legacy deny %s -> (%v, %v, %t, %t), want %q denied on generic recall",
				vc.Operation, grants, denies, recordOnly, recallDenied, vc.Name)
		}
	}
}
