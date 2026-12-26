// Package catalogview builds registries from an effective extension catalog.
package catalogview

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/approvalregistry"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/mcp/bindings"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmint"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/pkg/api"
)

// View holds registries derived from one EffectiveCatalog.
type View struct {
	// Unavailable is set when an applicable project catalog could not be verified.
	Unavailable     error
	Catalog         *extpacks.EffectiveCatalog
	Policy          []hintregistry.Entry
	Rules           *oar.RuleSet
	Anchors         *anchor.Registry
	ToolProfiles    []sandbox.ToolProfile
	AgentProfiles   []agentdef.Profile
	Approvals       []approvalregistry.Entry
	ApprovalRules   []extpacks.ApprovalRuleUnit
	Playbooks       *prompts.PlaybookMatcher
	ToolSchemas     *toolschema.Config
	Bindings        []bindings.Binding
	Contributions   *contribution.Set
	CredentialSlots *secretmint.Inspector
	// VocabularyNotes name a rule whose remedy another author's profile cannot
	// reach. The authoring gate prints them; nothing here fails for one.
	VocabularyNotes []string
	// RetiredUses are the retired tools installed packs name. The rest of each
	// pack applies.
	RetiredUses []toolvocab.RetiredUse

	// Detection packs compile only when requested.
	detectionOnce  sync.Once
	detectionPacks []detectionpack.Pack
}

// DetectionPacks returns contributed packs in catalog order.
func (v *View) DetectionPacks() []detectionpack.Pack {
	if v == nil {
		return nil
	}
	v.detectionOnce.Do(func() {
		// Resolve has already recorded loader diagnostics.
		v.detectionPacks, _ = extpacks.LoadEffectiveDetectionPacks(v.Catalog)
	})
	return v.detectionPacks
}

// WithRules returns the same catalog view with another rule set.
func (v *View) WithRules(rules *oar.RuleSet) *View {
	if v == nil || v.Rules == rules {
		return v
	}
	return &View{
		Unavailable:     v.Unavailable,
		Catalog:         v.Catalog,
		Policy:          v.Policy,
		Rules:           rules,
		Anchors:         v.Anchors,
		ToolProfiles:    v.ToolProfiles,
		AgentProfiles:   v.AgentProfiles,
		Approvals:       v.Approvals,
		ApprovalRules:   v.ApprovalRules,
		Playbooks:       v.Playbooks,
		ToolSchemas:     v.ToolSchemas,
		Bindings:        v.Bindings,
		Contributions:   v.Contributions,
		CredentialSlots: v.CredentialSlots,
		VocabularyNotes: v.VocabularyNotes,
		RetiredUses:     v.RetiredUses,
	}
}

// WithToolProfiles returns the same catalog view with another profile set.
func (v *View) WithToolProfiles(profiles []sandbox.ToolProfile) *View {
	if v == nil {
		return nil
	}
	return &View{
		Unavailable:     v.Unavailable,
		Catalog:         v.Catalog,
		Policy:          v.Policy,
		Rules:           v.Rules,
		Anchors:         v.Anchors,
		ToolProfiles:    profiles,
		AgentProfiles:   v.AgentProfiles,
		Approvals:       v.Approvals,
		ApprovalRules:   v.ApprovalRules,
		Playbooks:       v.Playbooks,
		ToolSchemas:     v.ToolSchemas,
		Bindings:        v.Bindings,
		Contributions:   v.Contributions,
		CredentialSlots: v.CredentialSlots,
		VocabularyNotes: v.VocabularyNotes,
		RetiredUses:     v.RetiredUses,
	}
}

// Get resolves an agent profile from this catalog view.
func (v *View) Get(id string) (agentdef.Profile, error) {
	if v != nil {
		for _, profile := range v.AgentProfiles {
			if profile.ID == id {
				return profile, nil
			}
		}
	}
	return agentdef.Profile{}, fmt.Errorf("agent profile %q not found in catalog view", id)
}

// Build constructs one complete catalog view.
func Build(ctx context.Context, moduleRoot string, eff *extpacks.EffectiveCatalog) (*View, error) {
	_ = ctx
	if eff == nil {
		return nil, fmt.Errorf("catalogview: nil effective catalog")
	}
	moduleRoot = strings.TrimSpace(moduleRoot)
	if moduleRoot == "" {
		return nil, fmt.Errorf("catalogview: empty module root")
	}

	policy, err := hintregistry.ListEffectiveWithCatalog(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview policy: %w", err)
	}

	// Bundled registries do not depend on a checkout config tree.
	if err := anchorcatalog.InstallBundled(); err != nil {
		return nil, fmt.Errorf("catalogview anchor catalog: %w", err)
	}
	schemaDir := configlayout.SchemasDir(moduleRoot)
	if err := oar.InstallEngineDeclarationBundled(schemaDir); err != nil {
		return nil, fmt.Errorf("catalogview oar capability: %w", err)
	}
	loader, err := oar.NewLoader(schemaDir)
	if err != nil {
		return nil, fmt.Errorf("catalogview oar loader: %w", err)
	}
	loader.SetDetectors(oar.HostDetectors(nil))
	// Tool schemas must precede rule compilation: next-steps args are checked
	// against them at load.
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview tool schemas: %w", err)
	}
	loader.SetToolSchemas(schemas)
	rules, err := loader.LoadEffectivePolicyEntries(policy)
	if err != nil {
		return nil, fmt.Errorf("catalogview rules: %w", err)
	}

	anchors, err := anchor.LoadRegistryFromConfigRootWithCatalogAndRules(eff, rules)
	if err != nil {
		return nil, fmt.Errorf("catalogview anchors: %w", err)
	}

	toolProfiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview tool profiles: %w", err)
	}

	agentProfiles, err := agentdef.LoadEffectiveWithCatalog(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview agent profiles: %w", err)
	}

	approvals, err := approvalregistry.ListEffectiveWithCatalog(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview approvals: %w", err)
	}
	approvalRules, _, err := extpacks.LoadEffectiveApprovalRules(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview approval rules: %w", err)
	}

	personaContract, err := prompts.LoadPersonaContractWithCatalog(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview persona contract: %w", err)
	}
	if err := validatePersonaCoverage(personaContract, agentProfiles); err != nil {
		return nil, fmt.Errorf("catalogview persona contract: %w", err)
	}
	vocabNotes, retiredUses, err := checkToolVocabulary(eff, toolProfiles, agentProfiles, rules, approvalRules)
	if err != nil {
		return nil, fmt.Errorf("catalogview tool vocabulary: %w", err)
	}
	playbooks, err := prompts.LoadPlaybookMatcherEffectiveWithCatalog(eff, personaContract)
	if err != nil {
		return nil, fmt.Errorf("catalogview playbooks: %w", err)
	}

	// Resolve has already recorded loader diagnostics.
	binds, _, err := extpacks.LoadEffectiveBindings(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview bindings: %w", err)
	}

	contributions, err := compileContributions(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview contributions: %w", err)
	}
	credentialSlots, err := compileCredentialSlots(eff)
	if err != nil {
		return nil, fmt.Errorf("catalogview credential slots: %w", err)
	}

	return &View{
		Catalog:         eff,
		Policy:          policy,
		Rules:           rules,
		Anchors:         anchors,
		ToolProfiles:    toolProfiles,
		AgentProfiles:   agentProfiles,
		Approvals:       approvals,
		ApprovalRules:   approvalRules,
		Playbooks:       playbooks,
		ToolSchemas:     schemas,
		Bindings:        binds,
		Contributions:   contributions,
		CredentialSlots: credentialSlots,
		VocabularyNotes: vocabNotes,
		RetiredUses:     retiredUses,
	}, nil
}

// compileContributions compiles the winning immutable units.
func compileContributions(eff *extpacks.EffectiveCatalog) (*contribution.Set, error) {
	var inputs []contribution.Input
	for _, id := range eff.LoadedUnitIDs() {
		u := eff.Loaded[id]
		kind, ok := contribution.KindForUnitRoot(u.Kind)
		if !ok {
			continue
		}
		origin := ""
		if path, ok := eff.UnitPath(id); ok {
			origin = path.String()
		}
		inputs = append(inputs, contribution.Input{
			UnitID:         id,
			Kind:           kind,
			ProviderPackID: u.WinnerPackID,
			Body:           u.Content,
			Origin:         origin,
		})
	}
	return contribution.Compile(contribution.CompileInput{
		Units:         inputs,
		Configuration: eff.Desired.Configuration,
		UnitProvider: func(id string) (string, bool) {
			_, provider, ok := eff.UnitContent(id)
			return provider, ok
		},
		PackPresent:   eff.PackContributed,
		PackDependsOn: eff.PackDependsOn,
		ProviderRank: func(packID string) contribution.ProviderRank {
			// Stock rank follows the bundled trust root.
			if eff.StockAuthority(packID) {
				return contribution.RankStock
			}
			return contribution.RankDevice
		},
	})
}

// validatePersonaCoverage checks worker personas; coordinators use surface templates.
func validatePersonaCoverage(contract *prompts.PersonaContract, profiles []agentdef.Profile) error {
	var ids []string
	for _, p := range profiles {
		if slices.Contains(p.TopologyRoles, agentdef.TopologyRoleCoordinator) {
			continue
		}
		ids = append(ids, p.ID)
	}
	return prompts.ValidatePersonaContractCoverage(contract, ids)
}

// checkToolVocabulary resolves the tool names this catalog's packs author and
// the remedies their rules state.
func checkToolVocabulary(
	eff *extpacks.EffectiveCatalog,
	toolProfiles []sandbox.ToolProfile,
	agentProfiles []agentdef.Profile,
	rules *oar.RuleSet,
	approvalRules []extpacks.ApprovalRuleUnit,
) ([]string, []toolvocab.RetiredUse, error) {
	// Malformed skills already surface as catalog diagnostics; this reads the
	// ones that loaded.
	loaded, _ := extpacks.LoadEffectiveSkills(eff)
	provenance := unitProvenance(eff)
	schemas, schemaDiags, err := extpacks.LoadEffectiveToolSchemas(eff)
	if err != nil {
		return nil, nil, err
	}
	retired := toolvocab.RetiredUses(provenance, toolProfiles, rules, loaded)
	retired = append(retired, retiredUnits(approvalRules, schemaDiags)...)
	var bundled []toolvocab.RetiredUse
	for _, use := range retired {
		if use.Pack == "" {
			bundled = append(bundled, use)
		}
	}
	if err := toolvocab.RefuseRetired(bundled); err != nil {
		return nil, nil, err
	}
	catalog, err := toolvocab.NewCatalog(schemas, toolProfiles, provenance)
	if err != nil {
		return nil, nil, err
	}
	if err := toolvocab.ValidateProfiles(catalog, toolProfiles); err != nil {
		return nil, nil, err
	}
	agents, surfaces, err := toolvocab.AgentSurfaces(agentProfiles, toolProfiles)
	if err != nil {
		return nil, nil, err
	}
	notes, err := toolvocab.CheckRules(catalog, surfaces, rules)
	if err != nil {
		return nil, nil, err
	}
	templateNotes, err := prompts.CheckTemplateVocabulary(eff)
	if err != nil {
		return nil, nil, err
	}
	notes = append(notes, templateNotes...)
	if isBundledStockOnly(eff) {
		return notes, nil, nil
	}
	return notes, retired, toolvocab.ValidateSkills(catalog, agents, loaded)
}

// retiredUnits lists the approval rules and tool schemas that name a retired
// tool.
func retiredUnits(rules []extpacks.ApprovalRuleUnit, schemas []extpacks.Diagnostic) []toolvocab.RetiredUse {
	var out []toolvocab.RetiredUse
	for _, rule := range rules {
		var named *toolcontract.RetiredToolError
		if rule.Category == api.ApprovalCategoryTool && errors.As(toolcontract.RetiredUse(rule.UnitID, rule.Pattern), &named) {
			out = append(out, toolvocab.RetiredUse{Pack: rule.PackID, Err: named})
		}
	}
	for _, diag := range schemas {
		tool := path.Base(diag.UnitID)
		if retirement, ok := toolcontract.Retired(tool); ok && diag.Code == extpacks.DiagRetiredToolNamed {
			named := &toolcontract.RetiredToolError{Site: diag.UnitID, Tool: tool, Retirement: retirement}
			out = append(out, toolvocab.RetiredUse{Pack: diag.PackID, Err: named})
		}
	}
	return out
}

// isBundledStockOnly reports whether every contributing pack in eff is an
// unmodified bundled stock pack (no non-stock packs, no disabled units, and no
// ownership overrides). Bundled stock skill vocabulary is verified by contract
// tests, so production boot skips redundant template-variant re-rendering.
func isBundledStockOnly(eff *extpacks.EffectiveCatalog) bool {
	if eff == nil || len(eff.Desired.Disabled) > 0 || len(eff.Desired.Own) > 0 {
		return false
	}
	contributing := 0
	for _, p := range eff.Packs {
		if !p.Contributing {
			continue
		}
		if !eff.StockAuthority(p.ID) {
			return false
		}
		contributing++
	}
	return contributing > 0
}

// unitProvenance answers which pack authored a unit. Bundled content reports ""
// so stock reads as one authority however many leaves ship it.
func unitProvenance(eff *extpacks.EffectiveCatalog) toolvocab.Provenance {
	author := func(unitID string) string {
		u, ok := eff.Loaded[unitID]
		if !ok || eff.StockAuthority(u.WinnerPackID) {
			return ""
		}
		return u.WinnerPackID
	}
	return toolvocab.Provenance{
		ToolSchema:  func(tool string) string { return author("tools/schemas/" + tool) },
		ToolProfile: func(id string) string { return author("tools/profiles/" + id) },
		Rule:        func(id string) string { return author("policy/" + id) },
		Skill:       func(name string) string { return author("skills/" + name) },
	}
}
