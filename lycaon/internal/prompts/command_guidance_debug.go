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
	"command": true, "command_mutation": true, "verify": true, "terminal_open": true,
}

// CommandGuidanceFactKeys lists every structured fact branched on by the
// command schema and prompt guidance templates.
func CommandGuidanceFactKeys() []string {
	return []string{
		"command_external_hidden",
		"command_external_shown",
		"command_on_floor",
		"is_coordinator",
		"platform_os",
		"private_tmp_programs",
		"profile_command_external_exec",
		"profile_command_mutation",
		"profile_command_network_egress",
		"profile_has_capture_page",
		"profile_has_command",
		"profile_has_command_output",
		"profile_has_command_stop",
		"profile_has_python",
		"profile_has_terminal_open",
		"profile_has_terminal_send",
		"profile_has_verify",
		"profile_has_wait",
		"profile_can_park_command",
		"profile_mutation_capable",
		"project_dir",
		"reviews_confined_writes",
		"root_count",
		"runner_direct_ip_tools",
		"runner_inline_wait_seconds",
		"runner_local_listen_tools",
		"runner_loopback_connect_tools",
		"runner_park_seconds",
		"runner_socket_tools",
		"runner_write_root_tools",
		"session_scratch_dir",
		"tool_profile",
		"workspace_roots",
	}
}

// ExtractCommandGuidanceFacts returns a map containing the structured facts
// from vars that command guidance templates branch on.
func ExtractCommandGuidanceFacts(vars map[string]any) map[string]any {
	out := make(map[string]any, len(CommandGuidanceFactKeys()))
	for _, k := range CommandGuidanceFactKeys() {
		if v, ok := vars[k]; ok {
			out[k] = v
		}
	}
	return out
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
	facts := ExtractCommandGuidanceFacts(vars)

	var templates []string
	hasCommand := slices.Contains(offered, "command")
	if hasCommand {
		templates = append(templates, "tools/schemas/command.yaml")
	}
	hasCommand = hasCommand || slices.Contains(reader.Requestable(), "command")

	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return templates, facts, err
	}
	catalog, err := UnitCatalogFor(eff)
	if err != nil {
		return templates, facts, err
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
	var errs []error
	for _, ref := range append(roots, units...) {
		seen, err := includesCache.get(eff.Revision+"\x00"+ref, func(string) (map[string]bool, error) {
			seen := map[string]bool{}
			return seen, collectIncludes(eff, ref, seen)
		})
		maps.Copy(included, seen)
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

// includesCache keeps what a template includes per catalog revision, since a
// snapshot is taken for every request.
var includesCache pathCache[map[string]bool]

// collectIncludes adds to seen each template that ref includes in any branch,
// at any depth.
func collectIncludes(eff *extpacks.EffectiveCatalog, ref string, seen map[string]bool) error {
	source, err := PromptLayers{Catalog: eff}.readBundled(ref)
	if err != nil {
		return fmt.Errorf("command guidance template %q: %w", ref, err)
	}
	tree, err := pongoplain.ParseTemplateTree(string(source))
	if err != nil {
		return fmt.Errorf("command guidance template %q: %w", ref, err)
	}
	var errs []error
	var walk func([]*pongoplain.TemplateNode)
	walk = func(nodes []*pongoplain.TemplateNode) {
		for _, n := range nodes {
			if n.Kind == pongoplain.NodeInclude && !seen[n.IncludeRef] {
				seen[n.IncludeRef] = true
				errs = append(errs, collectIncludes(eff, n.IncludeRef, seen))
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
