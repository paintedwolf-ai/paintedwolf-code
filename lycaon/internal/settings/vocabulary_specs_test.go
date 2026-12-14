package settings

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestApprovalConfigHasContentReflectsAllFields(t *testing.T) {
	if approvalConfigHasContent(ApprovalConfig{}, true) {
		t.Fatal("zero ApprovalConfig reported active")
	}
	if approvalConfigHasContent(ApprovalConfig{Rules: []ApprovalRule{}, Grants: []ApprovalGrant{}}, true) {
		t.Fatal("empty slices in ApprovalConfig reported active")
	}
	if projectOverlayActive(ApprovalConfig{}) {
		t.Fatal("zero project overlay reported active")
	}

	cfgType := reflect.TypeOf(ApprovalConfig{})
	for i := range cfgType.NumField() {
		field := cfgType.Field(i)
		if !field.IsExported() {
			continue
		}
		var cfg ApprovalConfig
		fv := reflect.ValueOf(&cfg).Elem().Field(i)
		switch field.Name {
		case "Rules":
			fv.Set(reflect.ValueOf([]ApprovalRule{{Category: ApprovalCategoryTool, Pattern: "x", Effect: ApprovalEffectAsk}}))
		case "Grants":
			fv.Set(reflect.ValueOf([]ApprovalGrant{{ID: "g1"}}))
		case "Posture":
			fv.Set(reflect.ValueOf(gate.PostureStrict))
		case "AIRationale", "NeverAsk":
			b := true
			fv.Set(reflect.ValueOf(&b))
		default:
			t.Fatalf("unhandled ApprovalConfig field %q in reflection test; update test fixture", field.Name)
		}
		if !approvalConfigHasContent(cfg, true) {
			t.Errorf("field %q set alone did not activate global approvalConfigHasContent", field.Name)
		}
		wantProject := field.Name != "Grants"
		if got := projectOverlayActive(cfg); got != wantProject {
			t.Errorf("field %q projectOverlayActive = %v, want %v", field.Name, got, wantProject)
		}
	}
}

func TestGrantCategoryConsumersFollowDeclaredSpecs(t *testing.T) {
	wireCats, err := enumvalues.Of[api.ApprovalGrantCategory]()
	if err != nil {
		t.Fatalf("enumvalues.Of[ApprovalGrantCategory]: %v", err)
	}
	allCats := make([]string, 0, len(wireCats)+4)
	for _, c := range wireCats {
		allCats = append(allCats, string(c))
	}
	allCats = append(allCats,
		hitl.ApprovalGrantCategoryCommand,
		hitl.ApprovalGrantCategorySocketCapability,
		hitl.ApprovalGrantCategoryControlPlane,
		hitl.ApprovalGrantCategoryTrustDestination,
	)
	g := &RuleApprovalGate{}
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "tool"},
		Scope:      hitl.ActionScope{ProjectID: "proj-1", SessionID: "chat-1"},
	}
	for _, cat := range allCats {
		spec, ok := hitl.ApprovalGrantCategorySpecFor(cat)
		if !ok {
			t.Fatalf("missing spec for %q", cat)
		}
		if got := deviceRungCategory(ApprovalCategory(cat)); got != spec.DeviceRungAllowed {
			t.Errorf("category %q deviceRungCategory = %v, want %v", cat, got, spec.DeviceRungAllowed)
		}
		if spec.InternalOnly {
			if got := durableSlotScope(ApprovalCategory(cat), gate.Reuse{Scope: gate.ScopeDevice}); got == hitl.ApprovalGrantScopeDevice {
				t.Errorf("internal-only category %q acquired device scope from durableSlotScope", cat)
			}
		}
		if spec.TypedOverlayMatcher {
			grant := hitl.ApprovalGrant{
				ProjectID: "proj-1",
				Predicate: hitl.ApprovalGrantPredicate{Category: cat, Pattern: "tool"},
			}
			if grantMatchesAction(grant, action) {
				t.Errorf("typed-overlay category %q matched generic grantMatchesAction", cat)
			}
		}
		if spec.StoredInExternalRuntime {
			grant := hitl.ApprovalGrant{
				ID:        "g-" + cat,
				Scope:     hitl.ApprovalGrantScopeProject,
				ProjectID: "proj-1",
				Predicate: hitl.ApprovalGrantPredicate{Category: cat, Pattern: "1.2.3.4"},
			}
			applied, err := g.ApplyGrant(grant)
			if applied || err != nil {
				t.Errorf("external-runtime category %q durable ApplyGrant = (%v, %v), want (false, nil)", cat, applied, err)
			}
		}
	}
}

func TestCoverageForRuleUsesCategorySpecificCopyOnly(t *testing.T) {
	typed := []struct {
		cat     ApprovalCategory
		pattern string
		want    string
	}{
		{ApprovalCategoryTool, "web_search", "the `web_search` tool"},
		{ApprovalCategoryPath, "/tmp/demo", "operations on the exact path `/tmp/demo`"},
		{ApprovalCategoryMCP, "github/issues", "the `github/issues` MCP action"},
		{ApprovalCategoryHostResource, "audio.input,screen.capture", "use of host resources `audio.input`, `screen.capture`"},
		{ApprovalCategory(hitl.ApprovalGrantCategoryExecutionCapability), string(hitl.ExecutionCapabilityHostExecution), hitl.ExecutionCapabilityCoverage(string(hitl.ExecutionCapabilityHostExecution))},
	}
	for _, tc := range typed {
		got := coverageForRule(ApprovalRule{Category: tc.cat, Pattern: tc.pattern})
		if got != tc.want {
			t.Errorf("coverageForRule(%q, %q) = %q, want %q", tc.cat, tc.pattern, got, tc.want)
		}
	}
	if got := coverageForRule(ApprovalRule{Category: ApprovalCategoryHost, Pattern: "api.example.com"}); got == "" || strings.Contains(got, "tool") {
		t.Errorf("coverageForRule(host) = %q, want host-specific non-tool copy", got)
	}
	if got := coverageForRule(ApprovalRule{Category: ApprovalCategoryAgentPolicy, Pattern: "AGENTS.md"}); got == "" || strings.Contains(got, "tool") {
		t.Errorf("coverageForRule(agent_policy) = %q, want agent-policy-specific non-tool copy", got)
	}

	nonRuleCategories := []ApprovalCategory{
		ApprovalCategoryCommand,
		ApprovalCategorySocketPath,
		ApprovalCategorySecret,
		ApprovalCategorySecretRedact,
		ApprovalCategoryActionSet,
		ApprovalCategoryPackageCoordinate,
		ApprovalCategoryLocalPort,
		ApprovalCategory(hitl.ApprovalGrantCategoryControlPlane),
		ApprovalCategory(hitl.ApprovalGrantCategoryTrustDestination),
		ApprovalCategory("undeclared_category"),
	}
	for _, cat := range nonRuleCategories {
		if got := coverageForRule(ApprovalRule{Category: cat, Pattern: "sample"}); got != "" {
			t.Errorf("coverageForRule(%q) = %q, want empty (must not fall back to generic tool copy)", cat, got)
		}
	}
}

func TestRealGrantDecisionsAcrossCategoriesAndScopes(t *testing.T) {
	store, err := NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	if err != nil {
		t.Fatalf("NewApprovalStoreAt: %v", err)
	}
	gateImpl := NewRuleApprovalGate(store, Sources{}).(*RuleApprovalGate)
	now := time.Now().UTC()

	// 1. Durable slot scope respects DeviceRungAllowed and never upgrades tool or internal-only categories to device.
	deviceReuse := gate.Reuse{Shape: gate.ReusePredicate, Scope: gate.ScopeDevice}
	scopeCases := []struct {
		cat  ApprovalCategory
		want hitl.ApprovalGrantScope
	}{
		{ApprovalCategoryHost, hitl.ApprovalGrantScopeDevice},
		{ApprovalCategoryPath, hitl.ApprovalGrantScopeDevice},
		{ApprovalCategoryMCP, hitl.ApprovalGrantScopeDevice},
		{ApprovalCategoryHostResource, hitl.ApprovalGrantScopeDevice},
		{ApprovalCategoryTool, hitl.ApprovalGrantScopeProject},
		{ApprovalCategoryCommand, hitl.ApprovalGrantScopeProject},
		{ApprovalCategory(hitl.ApprovalGrantCategoryControlPlane), hitl.ApprovalGrantScopeProject},
		{ApprovalCategory(hitl.ApprovalGrantCategoryTrustDestination), hitl.ApprovalGrantScopeProject},
		{ApprovalCategory(hitl.ApprovalGrantCategorySocketCapability), hitl.ApprovalGrantScopeProject},
	}
	for _, tc := range scopeCases {
		if got := durableSlotScope(tc.cat, deviceReuse); got != tc.want {
			t.Errorf("durableSlotScope(%q, device) = %q, want %q", tc.cat, got, tc.want)
		}
	}

	// 2. Real ApplyGrant + GrantCovers for chat vs project vs device on ordinary categories.
	matchingToolAction := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "web_search"},
		Scope:      hitl.ActionScope{ProjectID: "proj-1", SessionID: "chat-1"},
	}
	toolChatGrant := hitl.ApprovalGrant{
		ID:            "grant-tool-chat",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-1",
		ProjectID:     "proj-1",
		Predicate:     hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryTool, Pattern: "web_search"},
		Witness:       hitl.BoundaryWitness(matchingToolAction.Execution.Contained),
		GrantedAt:     now,
	}
	if applied, err := gateImpl.ApplyGrant(toolChatGrant); err != nil || !applied {
		t.Fatalf("ApplyGrant(tool chat) = (%v, %v), want (true, nil)", applied, err)
	}
	if !gateImpl.GrantCovers(matchingToolAction) {
		t.Fatal("expected chat tool grant to cover matching action in same chat")
	}
	otherChatAction := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "web_search"},
		Scope:      hitl.ActionScope{ProjectID: "proj-1", SessionID: "chat-2"},
	}
	if gateImpl.GrantCovers(otherChatAction) {
		t.Fatal("chat tool grant must not cover a different chat session")
	}

	hostDeviceGrant := hitl.ApprovalGrant{
		ID:                "grant-host-device",
		Scope:             hitl.ApprovalGrantScopeDevice,
		ProjectID:         "proj-1",
		Title:             hitl.TitleAllowOnThisDevice,
		Predicate:         hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHost, Pattern: "api.example.com"},
		Witness:           hitl.BoundaryWitness(hitl.Contained{}),
		GrantedByPersonID: "person-1",
		GrantedAt:         now,
	}
	if applied, err := gateImpl.ApplyGrant(hostDeviceGrant); err != nil || !applied {
		t.Fatalf("ApplyGrant(host device) = (%v, %v), want (true, nil)", applied, err)
	}
	if found, ok := gateImpl.FindGrantByID("grant-host-device"); !ok || found.Scope != hitl.ApprovalGrantScopeDevice {
		t.Fatalf("FindGrantByID(host device) = (%+v, %v), want device grant", found, ok)
	}

	// 3. Non-reusable internal categories cannot acquire chat, project, or device authority.
	for _, cat := range []string{
		hitl.ApprovalGrantCategoryCommand,
		hitl.ApprovalGrantCategoryControlPlane,
		hitl.ApprovalGrantCategoryTrustDestination,
	} {
		for _, scope := range []hitl.ApprovalGrantScope{
			hitl.ApprovalGrantScopeChat,
			hitl.ApprovalGrantScopeProject,
			hitl.ApprovalGrantScopeDevice,
		} {
			applied, err := gateImpl.ApplyGrant(hitl.ApprovalGrant{
				ID:            "grant-internal-" + cat + "-" + string(scope),
				Scope:         scope,
				ChatSessionID: "chat-1",
				ProjectID:     "proj-1",
				Predicate:     hitl.ApprovalGrantPredicate{Category: cat, Pattern: "sample"},
				GrantedAt:     now,
			})
			if applied || err == nil {
				t.Errorf("ApplyGrant(%q, %q) = (%v, %v), want (false, non-nil error)", cat, scope, applied, err)
			}
		}
	}

	// 4. Verify durable approvals.yaml contains only the persisted device host grant (no chat or internal-only grants).
	persisted := store.GlobalGrants()
	if len(persisted) != 1 || persisted[0].ID != "grant-host-device" {
		t.Fatalf("persisted durable grants = %+v, want only grant-host-device", persisted)
	}
}

func TestUnknownGrantCategoryRejectedAcrossAllScopesWithoutMutation(t *testing.T) {
	store, err := NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	if err != nil {
		t.Fatalf("NewApprovalStoreAt: %v", err)
	}
	gateImpl := NewRuleApprovalGate(store, Sources{}).(*RuleApprovalGate)
	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)
	permit := &hitl.PermitBinding{
		Identity:     hitl.EffectPermitIdentity{SessionID: "chat-1", ToolCallID: "call-1"},
		ActionDigest: "digest-1",
	}

	for _, scope := range []hitl.ApprovalGrantScope{
		hitl.ApprovalGrantScopeOnce,
		hitl.ApprovalGrantScopeChat,
		hitl.ApprovalGrantScopeProject,
		hitl.ApprovalGrantScopeDevice,
	} {
		grantID := "grant-unknown-" + string(scope)
		grant := hitl.ApprovalGrant{
			ID:                grantID,
			Scope:             scope,
			ChatSessionID:     "chat-1",
			ProjectID:         "proj-1",
			Title:             "Unknown category attempt",
			Predicate:         hitl.ApprovalGrantPredicate{Category: "undeclared_category", Pattern: "sample"},
			Witness:           hitl.BoundaryWitness(hitl.Contained{}),
			GrantedByPersonID: "person-1",
			GrantedAt:         now,
			ExpiresAt:         &future,
		}
		if scope == hitl.ApprovalGrantScopeOnce {
			grant.Permit = permit.Clone()
		}
		applied, err := gateImpl.ApplyGrant(grant)
		if applied || err == nil {
			t.Errorf("ApplyGrant(unknown, scope=%s) = (%v, %v), want (false, non-nil error)", scope, applied, err)
		}
		if _, found := gateImpl.FindGrantByID(grantID); found {
			t.Errorf("rejected unknown grant %q found in gate state", grantID)
		}
	}

	if live := gateImpl.ListGrants("chat-1"); len(live) != 0 {
		t.Errorf("session grants mutated after rejected unknown categories: %+v", live)
	}
	if persisted := store.GlobalGrants(); len(persisted) != 0 {
		t.Errorf("durable grants mutated after rejected unknown categories: %+v", persisted)
	}
}
