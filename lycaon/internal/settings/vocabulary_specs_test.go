package settings

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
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
	g := &RuleApprovalGate{}
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "tool"},
		Scope:      hitl.ActionScope{ProjectID: "proj-1", SessionID: "chat-1"},
	}
	for _, cat := range hitl.AllApprovalGrantCategories() {
		spec, ok := hitl.ApprovalGrantCategorySpecFor(cat)
		if !ok {
			t.Fatalf("missing spec for %q", cat)
		}
		if got := deviceRungCategory(ApprovalCategory(cat)); got != spec.DeviceRungAllowed {
			t.Errorf("category %q deviceRungCategory = %v, want %v", cat, got, spec.DeviceRungAllowed)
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
		if got := coverageForRule(ApprovalRule{Category: ApprovalCategory(cat), Pattern: "sample"}); got == "" && cat != hitl.ApprovalGrantCategoryExecutionCapability {
			t.Errorf("category %q coverageForRule returned empty", cat)
		}
	}
}
