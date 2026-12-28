package prompts

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRuntimePersonaValidationDoesNotEnforceAuthoringByteCap(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "load effective catalog", err)
	ref, err := TemplateRefForAgent(eff, "repo-researcher")
	testutil.FailErr(t, "resolve repo-researcher template ref", err)
	stockBytes, err := (PromptLayers{Catalog: eff}).readBundled(ref)
	testutil.FailErr(t, "read stock repo-researcher template", err)

	budgets, err := LoadPromptBudgets()
	testutil.FailErr(t, "load prompt budgets", err)
	capBytes := budgets.Sizes.Cap("worker_personas", "repo-researcher")
	if capBytes <= 0 {
		t.Fatalf("expected positive authoring byte cap for repo-researcher, got %d", capBytes)
	}

	overlayDir := t.TempDir()
	overridePath := filepath.Join(overlayDir, filepath.FromSlash(ref))
	testutil.FailErr(t, "create overlay template dir", os.MkdirAll(filepath.Dir(overridePath), 0o755))
	overrideTemplate := string(stockBytes) + "\n## Expanded runtime context\n\n{{ runtime_expansion }}\n"
	testutil.FailErr(t, "write overlay template", os.WriteFile(overridePath, []byte(overrideTemplate), 0o644))

	engine := NewFileTemplateEngineLayers(PromptLayers{
		Catalog:       eff,
		ProjectActive: overlayDir,
	})
	reader, err := DeclaredReader(eff, "repo-researcher")
	testutil.FailErr(t, "DeclaredReader repo-researcher", err)

	// Expand legitimately through RenderPersona beyond the authoring byte cap.
	expansion := strings.Repeat("- repository metadata fact\n", capBytes/20+10)
	occ := map[string]any{
		"runtime_expansion": expansion,
	}
	body, err := RenderPersona(context.Background(), engine, "repo-researcher", reader, occ)
	testutil.FailErr(t, "RenderPersona with legitimate oversized expansion", err)
	if len(body) <= capBytes {
		t.Fatalf("rendered runtime persona length %d did not exceed authoring cap %d", len(body), capBytes)
	}

	authoringViolations, err := ValidatePersonaRender("repo-researcher", body)
	testutil.FailErr(t, "validate authoring persona render", err)
	if !containsViolationPrefix(authoringViolations, "budget_exceeded:repo-researcher:") {
		t.Fatalf("authoring violations = %v, want budget_exceeded", authoringViolations)
	}

	// Control: RenderPersona still refuses an isolated overlay missing required headings
	// under equivalent occurrence inputs, after confirming template render itself succeeds
	// and produces a structured missing_heading violation.
	brokenDir := t.TempDir()
	brokenPath := filepath.Join(brokenDir, filepath.FromSlash(ref))
	testutil.FailErr(t, "create broken overlay dir", os.MkdirAll(filepath.Dir(brokenPath), 0o755))
	brokenTemplate := strings.Replace(overrideTemplate, `{% include "archetypes/explore_readonly.md" %}`, "", 1)
	testutil.FailErr(t, "write broken overlay template", os.WriteFile(brokenPath, []byte(brokenTemplate), 0o644))
	brokenEngine := NewFileTemplateEngineLayers(PromptLayers{
		Catalog:       eff,
		ProjectActive: brokenDir,
	})
	resolvedEngine, brokenID, brokenRef, brokenData, err := personaVars(context.Background(), brokenEngine, "repo-researcher", reader, occ)
	testutil.FailErr(t, "broken overlay persona vars", err)
	brokenBody, err := resolvedEngine.Render(context.Background(), brokenRef, brokenData)
	testutil.FailErr(t, "broken overlay template must still render", err)
	brokenViolations, err := validatePersonaContractRenderForReader(resolvedEngine.Layers().Catalog, reader, brokenData, brokenID, brokenBody)
	testutil.FailErr(t, "validate broken overlay render", err)
	if !containsViolationPrefix(brokenViolations, "missing_heading:") {
		t.Fatalf("broken overlay violations = %v, want missing_heading", brokenViolations)
	}
	if _, err := RenderPersona(context.Background(), brokenEngine, "repo-researcher", reader, occ); err == nil {
		t.Fatalf("RenderPersona accepted persona with missing_heading violations")
	}
}

func TestRenderPersonaHandlesDisabledWebSearchAndWithheldTools(t *testing.T) {
	engine := NewFileTemplateEngineLayers(PromptLayers{})
	profiles, err := declaredToolProfiles(nil)
	testutil.FailErr(t, "declaredToolProfiles", err)
	reader, err := NewReader(HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: false,
	}, TurnProjection{
		ProfileID: "implement",
		Offered:   []string{"command", "fetch_url", "complete_leg", "update_progress"},
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader implementer web=false", err)
	rendered, err := RenderPersona(context.Background(), engine, "implementer", reader, nil)
	testutil.FailErr(t, "RenderPersona implementer web=false", err)
	if !strings.Contains(rendered, "External facts:") {
		t.Fatalf("expected External facts fallback when WebSearch=false, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "web_search") {
		t.Fatalf("implementer rendered unoffered web_search when WebSearch=false:\n%s", rendered)
	}
}

func containsViolationPrefix(violations []string, prefix string) bool {
	for _, violation := range violations {
		if strings.HasPrefix(violation, prefix) {
			return true
		}
	}
	return false
}
