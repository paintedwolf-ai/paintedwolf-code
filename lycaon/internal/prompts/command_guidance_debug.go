package prompts

import (
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/promptunit"
)

// commandGuidancePartials are the partials that carry command guidance. The
// snapshot lists those that the prompt's own templates include.
var commandGuidancePartials = []string{
	"partials/command-surface.md",
	"partials/temporary-storage.md",
	"partials/sandbox-confinement.md",
	"partials/capability-request-grammar.md",
}

// commandRoutes are the reach marks by which a prompt unit attaches to
// running commands.
var commandRoutes = map[string]bool{
	"command": true, "command_mutation": true, "terminal_open": true,
}

// commandGuidanceContextFacts are recorded for the reader of a snapshot, whether
// or not a template refers to them.
var commandGuidanceContextFacts = []string{
	"command_external_shown",
	"command_on_floor",
	"is_coordinator",
	"platform_os",
	"profile_has_python",
	"profile_mutation_capable",
	"project_dir",
	"tool_profile",
	"workspace_roots",
}

// CommandGuidanceFactKeys lists the facts a snapshot records: the context
// facts, and every fact that the command guidance partials and the units
// attached to a command route refer to, in any branch and through any include.
// A member of a nested family is named by its selector, such as can_run.git.
// The command schema is not a template and refers to none. An error names a
// template that could not be read; the list then holds the facts of the rest.
func CommandGuidanceFactKeys() ([]string, error) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return commandGuidanceContextFacts, err
	}
	catalog, err := UnitCatalogFor(eff)
	errs := []error{err}
	// A partial that the catalog does not hold is an error only for a template
	// that includes it.
	refs := slices.DeleteFunc(slices.Clone(commandGuidancePartials), func(ref string) bool {
		_, held := TemplateUnitID(eff, ref)
		return !held
	})
	for _, unit := range catalog.Units() {
		if unit.AttachedTo(commandRoutes) {
			refs = append(refs, unit.Ref+".md")
		}
	}
	keys := map[string]bool{}
	for _, key := range commandGuidanceContextFacts {
		keys[key] = true
	}
	for _, ref := range refs {
		read, err := readGuidanceTemplate(eff, ref)
		maps.Copy(keys, read.facts)
		errs = append(errs, err)
	}
	return slices.Sorted(maps.Keys(keys)), errors.Join(errs...)
}

// ExtractCommandGuidanceFacts returns the facts of CommandGuidanceFactKeys that
// vars holds, with the error of that list.
func ExtractCommandGuidanceFacts(vars map[string]any) (map[string]any, error) {
	keys, err := CommandGuidanceFactKeys()
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		if v, ok := vars[key]; ok {
			out[key] = v
			continue
		}
		family, member, nested := strings.Cut(key, ".")
		if nested {
			switch members := vars[family].(type) {
			case map[string]bool:
				out[key] = members[member]
			case map[string]string:
				out[key] = members[member]
			}
		}
	}
	return out, err
}

// CommandGuidanceSnapshotInput carries the request facts command-guidance
// debug metadata records beside the request's Reader.
type CommandGuidanceSnapshotInput struct {
	AgentType             string
	ProjectDir            string
	SessionScratchDir     string
	Posture               gate.Posture
	CommandExternalHidden bool
}

// BuildCommandGuidanceSnapshot computes the rendered command-guidance
// template/partial/unit list and structured fact map for a request's Reader.
// The units are those the prompt itself selects, and the partials those its
// agent template and units include. An error names a template that could not
// be read; the list then holds what could.
func BuildCommandGuidanceSnapshot(reader Reader, in CommandGuidanceSnapshotInput) ([]string, map[string]any, error) {
	if !reader.Valid() {
		return nil, nil, nil
	}
	offered := reader.Offered()
	vars := AgentPromptSurfaceTemplateVars(AgentPromptSurface{
		SessionScratchDir:     strings.TrimSpace(in.SessionScratchDir),
		Posture:               in.Posture,
		CommandExternalHidden: in.CommandExternalHidden,
	})
	vars["platform_os"] = runtime.GOOS
	vars["project_dir"] = strings.TrimSpace(in.ProjectDir)
	if merged, mergeErr := Vars(reader, vars); mergeErr == nil {
		vars = merged
	}
	facts, factsErr := ExtractCommandGuidanceFacts(vars)

	var templates []string
	hasCommand := slices.Contains(offered, "command")
	if hasCommand {
		templates = append(templates, "tools/schemas/command.yaml")
	}
	hasCommand = hasCommand || slices.Contains(reader.Requestable(), "command")

	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return templates, facts, errors.Join(factsErr, err)
	}
	catalog, err := UnitCatalogFor(eff)
	if err != nil {
		return templates, facts, errors.Join(factsErr, err)
	}
	var roots []string
	agent := strings.TrimSpace(in.AgentType)
	if agent == "" && reader.Selection().Host == promptunit.HostCoordinator {
		agent = CoordinatorProfileID
	}
	if profile, ok := agentdef.ProfileFor(agent); ok {
		if ref := strings.TrimSpace(profile.SystemPromptTemplate); ref != "" {
			roots = append(roots, ref)
		}
	}
	rendered := catalog.Rendered(reader.Selection())
	var units []string
	for _, slot := range promptunit.Slots() {
		for _, unit := range rendered[slot] {
			if unit.AttachedTo(commandRoutes) {
				units = append(units, unit.Ref+".md")
			}
		}
	}
	included := map[string]bool{}
	errs := []error{factsErr}
	for _, ref := range append(roots, units...) {
		read, err := readGuidanceTemplate(eff, ref)
		maps.Copy(included, read.includes)
		errs = append(errs, err)
	}
	for _, partial := range commandGuidancePartials {
		commandOnly := partial == "partials/command-surface.md" || partial == "partials/temporary-storage.md"
		if included[partial] && (hasCommand || !commandOnly) {
			templates = append(templates, partial)
		}
	}
	return append(templates, units...), facts, errors.Join(errs...)
}

// guidanceTemplate is what a template reads, in any branch and at any depth of
// include.
type guidanceTemplate struct {
	includes map[string]bool
	facts    map[string]bool
}

// guidanceTemplates keeps the reads of a template per catalog revision, since a
// snapshot is taken for every request.
var guidanceTemplates pathCache[guidanceTemplate]

func readGuidanceTemplate(eff *extpacks.EffectiveCatalog, ref string) (guidanceTemplate, error) {
	return guidanceTemplates.get(eff.Revision+"\x00"+ref, func(string) (guidanceTemplate, error) {
		read := guidanceTemplate{includes: map[string]bool{}, facts: map[string]bool{}}
		return read, read.collect(eff, ref)
	})
}

func (g guidanceTemplate) collect(eff *extpacks.EffectiveCatalog, ref string) error {
	source, err := PromptLayers{Catalog: eff}.readBundled(ref)
	if err != nil {
		return fmt.Errorf("command guidance template %q: %w", ref, err)
	}
	tree, err := pongoplain.ParseTemplateTree(string(source))
	if err != nil {
		return fmt.Errorf("command guidance template %q: %w", ref, err)
	}
	for _, fact := range pongoplain.VariableReferences(string(source)) {
		g.facts[fact] = true
	}
	var errs []error
	var walk func([]*pongoplain.TemplateNode)
	walk = func(nodes []*pongoplain.TemplateNode) {
		for _, n := range nodes {
			if n.Kind == pongoplain.NodeInclude && !g.includes[n.IncludeRef] {
				g.includes[n.IncludeRef] = true
				errs = append(errs, g.collect(eff, n.IncludeRef))
			}
			for _, br := range n.Branches {
				walk(br.Body)
			}
			walk(n.Body)
			walk(n.EmptyBody)
		}
	}
	walk(tree.Nodes)
	return errors.Join(errs...)
}
