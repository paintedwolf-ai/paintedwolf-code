package workflowfixture

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/drafts/draftstest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func ContractWorkflowComposer(t *testing.T) *workflowcomposition.Composer {
	t.Helper()
	moduleRoot := filepath.Join(contractcheck.RepoRoot(t), "lycaon")
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	contractcheck.FailErr(t, "build conditions registry", err)
	agents := orchestration.NewMemoryAgentRegistry()
	if err := orchestration.LoadRequiredAgentRegistry(context.Background(), agents); err != nil {
		contractcheck.FailErr(t, "agents.LoadRequiredAgentRegistry failed", err)
	}
	policy, err := workflowcomposition.LoadComposePolicy()
	contractcheck.FailErr(t, "workflowcomposition.LoadComposePolicy failed", err)
	return &workflowcomposition.Composer{
		ModuleRoot:   moduleRoot,
		SessionStore: draftstest.NewStore(t, "contract-session"),
		Registry:     reg,
		Agents:       agents,
		Policy:       policy,
	}
}

func ContractWorkflowTemplates(t *testing.T) workflowcomposition.TemplateCatalog {
	t.Helper()
	catalog, err := workflowcomposition.LoadTemplatesEffective(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "load workflow templates", err)
	return catalog
}

func ContractBundledManifests(t *testing.T) map[string]workflowdef.Manifest {
	t.Helper()
	reg, err := workflowdef.RegistryFromDirs("")
	contractcheck.FailErr(t, "workflow.RegistryFromDirs failed", err)
	return reg.All()
}

func ContractAllResolvedManifests(t *testing.T) map[string]workflowdef.Manifest {
	t.Helper()
	out, err := AllResolvedManifests()
	contractcheck.FailErr(t, "resolve workflow manifests", err)
	return out
}

// AllResolvedManifests returns the bundled manifests and every bundled
// template expanded and resolved against them, keyed "template:<id>".
func AllResolvedManifests() (map[string]workflowdef.Manifest, error) {
	reg, err := workflowdef.RegistryFromDirs("")
	if err != nil {
		return nil, err
	}
	bundled := reg.All()
	stock, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	templates, err := workflowcomposition.LoadTemplatesEffective(stock)
	if err != nil {
		return nil, err
	}
	out := reg.All()
	for id, tpl := range templates {
		params := map[string]any{"workflow_id": "contract-" + id}
		if id == "clarify-then-implement-template" {
			params["question"] = "Contract test question?"
		}
		yaml, err := tpl.Expand(params)
		if err != nil {
			return nil, fmt.Errorf("template %q expand: %w", id, err)
		}
		raw, err := workflowdef.ParseManifestYAML(yaml)
		if err != nil {
			return nil, fmt.Errorf("template %q parse: %w", id, err)
		}
		merged := map[string]workflowdef.Manifest{}
		for k, v := range bundled {
			merged[k] = v
		}
		merged[raw.ID+"@"+raw.Version] = raw
		resolved, err := workflowdef.ResolveManifestChain(raw, merged)
		if err != nil {
			return nil, fmt.Errorf("template %q resolve: %w", id, err)
		}
		out["template:"+id] = resolved
	}
	return out, nil
}

func templateComposeParams(id string) map[string]any {
	params := map[string]any{"workflow_id": "contract-" + id}
	if id == "clarify-then-implement-template" {
		params["question"] = "Which API surface?"
	}
	return params
}

func ComposeTemplate(t *testing.T, c *workflowcomposition.Composer, templateID string) *workflowcomposition.ComposeResult {
	t.Helper()
	result, err := c.ComposeFromTemplate(context.Background(), workflowcomposition.ComposeFromTemplateRequest{
		SessionID:  "contract-session",
		TemplateID: templateID,
		Params:     templateComposeParams(templateID),
		CreatedBy:  "coordinator",
	})
	if err != nil {
		t.Fatalf("compose template %q: %v", templateID, err)
	}
	return result
}

func validateFeedbackSummaryMatchesManifest(summary api.ComposeEffectiveSummary, m workflowdef.Manifest) error {
	expected := make(map[string]workflowdef.PhaseDef)
	for _, p := range m.PhaseDefs {
		fb := p.OnEnter.RequestUserFeedback
		if fb != nil && !fb.ResolvedResponseType().IsChoice() {
			expected[p.ID] = p
		}
	}
	seen := make(map[string]bool, len(summary.Feedback))
	for _, fb := range summary.Feedback {
		if seen[fb.ID] {
			return fmt.Errorf("feedback phase %q appears more than once in effective_summary", fb.ID)
		}
		seen[fb.ID] = true
		def, ok := m.PhaseByID(fb.ID)
		if !ok {
			return fmt.Errorf("feedback phase %q missing from manifest %s@%s", fb.ID, m.ID, m.Version)
		}
		if def.OnEnter.RequestUserFeedback == nil {
			return fmt.Errorf("phase %q in feedback_phases lacks request_user_feedback", fb.ID)
		}
		if def.OnEnter.RequestUserFeedback.ResolvedResponseType().IsChoice() {
			return fmt.Errorf("choice phase %q belongs in decision_phases, not feedback_phases", fb.ID)
		}
		if strings.TrimSpace(fb.Prompt) == "" {
			return fmt.Errorf("feedback phase %q missing prompt in effective_summary", fb.ID)
		}
		if fb.Prompt != def.OnEnter.RequestUserFeedback.Prompt {
			return fmt.Errorf("feedback phase %q prompt mismatch: summary %q manifest %q", fb.ID, fb.Prompt, def.OnEnter.RequestUserFeedback.Prompt)
		}
	}
	for _, p := range m.PhaseDefs {
		if _, want := expected[p.ID]; want && !seen[p.ID] {
			return fmt.Errorf("manifest feedback phase %q missing from effective_summary.feedback_phases", p.ID)
		}
	}
	return nil
}

func AssertFeedbackSummaryMatchesManifest(t *testing.T, summary api.ComposeEffectiveSummary, m workflowdef.Manifest) {
	t.Helper()
	contractcheck.FailErr(t, "validateFeedbackSummaryMatchesManifest failed", validateFeedbackSummaryMatchesManifest(summary, m))
}

func validateDecisionSummaryMatchesManifest(summary api.ComposeEffectiveSummary, m workflowdef.Manifest) error {
	expected := make(map[string]workflowdef.PhaseDef)
	for _, p := range m.PhaseDefs {
		fb := p.OnEnter.RequestUserFeedback
		if fb != nil && fb.ResolvedResponseType().IsChoice() {
			expected[p.ID] = p
		}
	}
	seen := make(map[string]bool, len(summary.Decisions))
	for _, dec := range summary.Decisions {
		if seen[dec.ID] {
			return fmt.Errorf("decision phase %q appears more than once in effective_summary", dec.ID)
		}
		seen[dec.ID] = true
		def, ok := m.PhaseByID(dec.ID)
		if !ok {
			return fmt.Errorf("decision phase %q missing from manifest %s@%s", dec.ID, m.ID, m.Version)
		}
		fb := def.OnEnter.RequestUserFeedback
		if fb == nil || !fb.ResolvedResponseType().IsChoice() {
			return fmt.Errorf("phase %q in decision_phases lacks a choice request_user_feedback", dec.ID)
		}
		if strings.TrimSpace(dec.Prompt) == "" {
			return fmt.Errorf("decision phase %q missing prompt in effective_summary", dec.ID)
		}
		if dec.Prompt != fb.Prompt {
			return fmt.Errorf("decision phase %q prompt mismatch: summary %q manifest %q", dec.ID, dec.Prompt, fb.Prompt)
		}
		wantOpts := fb.Options
		if len(dec.Options) != len(wantOpts) {
			return fmt.Errorf("decision phase %q options len = %d want %d", dec.ID, len(dec.Options), len(wantOpts))
		}
		for i := range wantOpts {
			if dec.Options[i] != wantOpts[i] {
				return fmt.Errorf("decision phase %q option[%d] = %q want %q", dec.ID, i, dec.Options[i], wantOpts[i])
			}
		}
	}
	for _, p := range m.PhaseDefs {
		if _, want := expected[p.ID]; want && !seen[p.ID] {
			return fmt.Errorf("manifest decision phase %q missing from effective_summary.decision_phases", p.ID)
		}
	}
	return nil
}

func AssertDecisionSummaryMatchesManifest(t *testing.T, summary api.ComposeEffectiveSummary, m workflowdef.Manifest) {
	t.Helper()
	contractcheck.FailErr(t, "validateDecisionSummaryMatchesManifest failed", validateDecisionSummaryMatchesManifest(summary, m))
}

func HumanInputPhases(m workflowdef.Manifest) []workflowdef.PhaseDef {
	var out []workflowdef.PhaseDef
	for _, p := range m.PhaseDefs {
		if p.OnEnter.RequestUserFeedback != nil {
			out = append(out, p)
		}
	}
	return out
}
