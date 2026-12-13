package extpacks

import (
	"path/filepath"
	"slices"
	"strings"
)

// kindRootSpec declares every property of one pack content kind root.
// kindRoots is the one definition of the kind roots: inventory walks them in
// order, and the project-scope class, provider scoping, unit-id rule and OAR
// upgrade of a root all read its entry.
type kindRootSpec struct {
	Root  string
	Scope ProjectScopeClass
	// ProviderScoped namespaces the root's unit ids by their providing pack.
	ProviderScoped bool
	// UpgradesOAR upgrades each unit to the current OAR draft on inventory.
	UpgradesOAR bool
	// ReaderTemplates: the root's Markdown units are prompt templates whose
	// reader-fact references are checked against the declared vocabulary.
	ReaderTemplates bool
	// UnitID maps a path under the root to its public unit id, or "" for a
	// file that is not a unit; parts are rel's slash-separated segments.
	UnitID func(packID, rel string, parts []string) string
}

var kindRoots = append([]kindRootSpec{
	{Root: "policy", Scope: ScopeAdditive, UpgradesOAR: true, UnitID: policyUnitID},
	{Root: "guidance", Scope: ScopeShared, ReaderTemplates: true, UnitID: guidanceUnitID},
	{Root: "workflows", Scope: ScopeShared, UnitID: workflowUnitID},
	// Sealed copies serve existing runs; projects cannot replace them.
	{Root: ArchiveKindRoot, Scope: ScopeDeviceOnly, UnitID: func(_, _ string, parts []string) string { return archiveUnitID(parts) }},
	{Root: "agents", Scope: ScopeShared, ReaderTemplates: true, UnitID: stemUnitID(".md", ".yaml")},
	{Root: "tools", Scope: ScopeDeviceOnly, UnitID: stemUnitID(".yaml", ".yml", ".md")},
	{Root: "approvals", Scope: ScopeAdditive, UnitID: stemUnitID(".yaml", ".yml", ".md")},
	{Root: "playbooks", Scope: ScopeAdditive, UnitID: stemUnitID(".yaml", ".yml", ".md")},
	{Root: "skills", Scope: ScopeDeviceOnly, UnitID: skillUnitID},
	{Root: "host/bindings", Scope: ScopeDeviceOnly, UnitID: stemUnitID(".yaml", ".yml")},
	// Recognition rules require device installation.
	{Root: DetectionPackKindRoot, Scope: ScopeDeviceOnly, ProviderScoped: true, UnitID: func(packID, _ string, parts []string) string {
		return detectionPackUnitID(packID, parts)
	}},
	{Root: CredentialSlotsKindRoot, Scope: ScopeDeviceOnly, ProviderScoped: true, UnitID: credentialSlotUnitID},
	{Root: "host/user-notices", Scope: ScopeDeviceOnly, UnitID: stemUnitID(".yaml", ".yml")},
	{Root: NextStepsKindRoot, Scope: ScopeAdditive, UnitID: stemUnitID(".yaml", ".yml")},
	{Root: "shared", Scope: ScopeShared, ReaderTemplates: true, UnitID: stemUnitID(".md", ".yaml")},
	{Root: "mcp_bindings", Scope: ScopeDeviceOnly, UnitID: mcpBindingUnitID},
}, contributionRoots()...)

var kindRootByName = func() map[string]kindRootSpec {
	out := make(map[string]kindRootSpec, len(kindRoots))
	for _, spec := range kindRoots {
		out[spec.Root] = spec
	}
	return out
}()

// IsReaderTemplateUnit reports whether unitID sits under a reader-template
// kind root.
func IsReaderTemplateUnit(unitID string) bool {
	return kindRootByName[KindRootForUnitID(unitID)].ReaderTemplates
}

// contributionRoots gives each contribution kind its root. Contributions
// require device installation. extpacks stays below contribution in the import
// graph; TestContributionKindsMatchInventoryRoots keeps this list closed
// against contribution.Kinds.
func contributionRoots() []kindRootSpec {
	roots := []string{
		CommandsKindRoot,
		ContributionRootPrefix + "menus",
		KeybindingsKindRoot,
		ContributionRootPrefix + "editor-actions",
		ContributionRootPrefix + "configuration",
		ContributionRootPrefix + "mcp-requirements",
		ContributionRootPrefix + "search-sources",
		ContributionRootPrefix + "operations",
		ThemesKindRoot,
	}
	out := make([]kindRootSpec, 0, len(roots))
	for _, root := range roots {
		out = append(out, kindRootSpec{
			Root: root, Scope: ScopeDeviceOnly, ProviderScoped: true,
			UnitID: contributionUnitID,
		})
	}
	return out
}

// contributionUnitID maps contributions/<kind>/<name>.yaml to
// contributions/<kind>/<pack-id>:<name>; each contribution is one flat YAML file.
func contributionUnitID(packID, _ string, parts []string) string {
	if len(parts) != 3 || !strings.HasSuffix(parts[2], ".yaml") {
		return ""
	}
	stem := strings.TrimSuffix(parts[2], ".yaml")
	if stem == "" {
		return ""
	}
	return parts[0] + "/" + parts[1] + "/" + packID + ProviderSeparator + stem
}

// stemUnitID admits a path ending in one of extensions; its unit id is the
// path with each extension trimmed in turn.
func stemUnitID(extensions ...string) func(string, string, []string) string {
	return func(_, rel string, _ []string) string {
		if !slices.ContainsFunc(extensions, func(ext string) bool { return strings.HasSuffix(rel, ext) }) {
			return ""
		}
		for _, ext := range extensions {
			rel = strings.TrimSuffix(rel, ext)
		}
		return rel
	}
}

func mcpBindingUnitID(_, _ string, parts []string) string {
	// mcp_bindings/<id>.yaml → mcp_bindings/<id>.
	if len(parts) != 2 {
		return ""
	}
	leaf := parts[1]
	stem := strings.TrimSuffix(strings.TrimSuffix(leaf, ".yaml"), ".yml")
	if stem == "" || stem == leaf {
		return ""
	}
	return MCPBindingUnitID(stem)
}

func workflowUnitID(_, _ string, parts []string) string {
	// workflows/<id>/workflow.yaml → workflows/<id>
	if len(parts) >= 2 && parts[len(parts)-1] == "workflow.yaml" {
		return "workflows/" + parts[1]
	}
	// workflows/_templates/name.yaml → workflows/_templates/name (same for _topologies)
	if len(parts) >= 3 && strings.HasPrefix(parts[1], "_") {
		leaf := parts[len(parts)-1]
		stem := strings.TrimSuffix(strings.TrimSuffix(leaf, ".yaml"), ".yml")
		if stem == "" || stem == leaf {
			return ""
		}
		return "workflows/" + parts[1] + "/" + stem
	}
	return ""
}

// skillUnitID: only SKILL.md defines a unit; adjacent files remain its payload.
func skillUnitID(_, _ string, parts []string) string {
	if len(parts) == 3 && parts[2] == "SKILL.md" {
		return "skills/" + parts[1]
	}
	return ""
}

func policyUnitID(_, _ string, parts []string) string {
	if len(parts) != 2 {
		return ""
	}
	ext := filepath.Ext(parts[1])
	if ext != ".json" && ext != ".yaml" && ext != ".yml" {
		return ""
	}
	return "policy/" + strings.TrimSuffix(parts[1], ext)
}

func guidanceUnitID(_, rel string, parts []string) string {
	if strings.HasSuffix(parts[len(parts)-1], ".md") {
		// guidance/foo.md or guidance/enrich/foo.md
		return strings.TrimSuffix(rel, ".md")
	}
	// Gate feedback participates in the catalog revision; other guidance YAML is fixed.
	if len(parts) == 3 && parts[1] == GuidanceGateFeedbackDir && strings.HasSuffix(parts[2], ".yaml") {
		return strings.TrimSuffix(rel, ".yaml")
	}
	return ""
}

func credentialSlotUnitID(packID, _ string, parts []string) string {
	if len(parts) != 3 || !strings.HasSuffix(parts[2], ".yaml") {
		return ""
	}
	stem := strings.TrimSuffix(parts[2], ".yaml")
	if stem == "" || strings.HasPrefix(stem, ".") || strings.HasPrefix(stem, "_") || strings.Contains(stem, ProviderSeparator) {
		return ""
	}
	return CredentialSlotsKindRoot + "/" + packID + ProviderSeparator + stem
}
