package prompts

import (
	"runtime"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/promptunit"
)

// sandboxConfinementPartial is the partial an agent's own system prompt
// template includes when it carries sandbox-confinement guidance.
const sandboxConfinementPartial = "partials/sandbox-confinement.md"

// commandGuidanceTemplates lists the command schema and prompt guidance
// templates whose referenced facts are derived for diagnostics.
var commandGuidanceTemplates = []string{
	"tools/schemas/command.yaml",
	"partials/command-surface.md",
	"partials/temporary-storage.md",
	"partials/sandbox-confinement.md",
	"units/coordinator-host-runner.md",
	"units/secure-by-default-run.md",
	"units/runner-operating-procedure.md",
	"partials/capability-request-grammar.md",
}

// commandGuidanceSnapshotExtraKeys lists diagnostic metadata facts recorded
// alongside the facts derived from command guidance templates.
var commandGuidanceSnapshotExtraKeys = []string{
	"command_external_shown",
	"command_on_floor",
	"is_coordinator",
	"platform_os",
	"project_dir",
	"tool_profile",
	"workspace_roots",
}

// CommandGuidanceFactRecordDecision reports whether a fact has an explicit
// diagnostic recording decision and whether its value may be recorded.
func CommandGuidanceFactRecordDecision(key string) (record bool, decided bool) {
	switch key {
	case "can_command_verify",
		"can_run",
		"command_external_hidden",
		"command_external_shown",
		"command_on_floor",
		"has_git",
		"has_workspace_roots",
		"is_coordinator",
		"platform_os",
		"profile_can_park_command",
		"profile_can_request",
		"profile_command_external_exec",
		"profile_command_mutation",
		"profile_command_network_egress",
		"profile_has_capture_page",
		"profile_has_code_rewrite",
		"profile_has_command",
		"profile_has_command_output",
		"profile_has_command_stop",
		"profile_has_summarize",
		"profile_has_survey_repo",
		"profile_has_task",
		"profile_has_terminal_open",
		"profile_has_terminal_send",
		"profile_has_verify",
		"profile_has_wait",
		"profile_has_write_tools",
		"project_dir",
		"reviews_confined_writes",
		"root_count",
		"runner_capability_request_tools",
		"runner_direct_ip_tools",
		"runner_inline_wait_seconds",
		"runner_local_listen_tools",
		"runner_loopback_connect_tools",
		"runner_park_seconds",
		"runner_secret_variable_tools",
		"runner_socket_tools",
		"runner_socks_proxy_tools",
		"runner_write_root_tools",
		"secret_process_env_admitted",
		"session_scratch_dir",
		"tool_profile",
		"workspace_roots":
		return true, true
	default:
		return false, false
	}
}

// CommandGuidanceTemplateFacts parses the command guidance templates from the
// active catalog and returns the sorted list of every top-level fact they
// reference (excluding loop and with-scoped variables).
func CommandGuidanceTemplateFacts() ([]string, error) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	visited := map[string]bool{}
	var visitRef func(string) error
	visitRef = func(ref string) error {
		if visited[ref] {
			return nil
		}
		visited[ref] = true
		var content []byte
		if _, unit, ok := ResolveCatalogTemplateUnit(eff, ref); ok {
			content = unit.Content
		} else if id := extpacks.UnitIDFor("", ref); id != "" && eff.HasLoaded(id) {
			content = eff.Loaded[id].Content
		} else {
			return nil
		}
		tree, parseErr := pongoplain.ParseTemplateTree(string(content))
		if parseErr != nil {
			return parseErr
		}
		var walk func([]*pongoplain.TemplateNode, map[string]bool) error
		walk = func(nodes []*pongoplain.TemplateNode, bound map[string]bool) error {
			recordExpr := func(e *pongoplain.Expr) {
				if e == nil {
					return
				}
				for _, ident := range e.Identifiers() {
					root, _, _ := strings.Cut(ident, ".")
					if root == "" || root == "forloop" || bound[root] {
						continue
					}
					seen[root] = true
				}
			}
			for _, n := range nodes {
				recordExpr(n.Expr)
				switch n.Kind {
				case pongoplain.NodeInclude:
					if err := visitRef(n.IncludeRef); err != nil {
						return err
					}
				case pongoplain.NodeIf:
					for _, br := range n.Branches {
						recordExpr(br.Expr)
						if err := walk(br.Body, bound); err != nil {
							return err
						}
					}
				case pongoplain.NodeFor:
					inner := make(map[string]bool, len(bound)+len(n.LoopVars))
					for k, v := range bound {
						inner[k] = v
					}
					for _, lv := range n.LoopVars {
						inner[lv] = true
					}
					if err := walk(n.Body, inner); err != nil {
						return err
					}
					if err := walk(n.EmptyBody, bound); err != nil {
						return err
					}
				case pongoplain.NodeWith:
					inner := make(map[string]bool, len(bound)+len(n.Bindings))
					for k, v := range bound {
						inner[k] = v
					}
					for _, b := range n.Bindings {
						recordExpr(b.Expr)
						inner[b.Name] = true
					}
					if err := walk(n.Body, inner); err != nil {
						return err
					}
				default:
					if err := walk(n.Body, bound); err != nil {
						return err
					}
					if err := walk(n.EmptyBody, bound); err != nil {
						return err
					}
				}
			}
			return nil
		}
		return walk(tree.Nodes, map[string]bool{})
	}
	for _, ref := range commandGuidanceTemplates {
		if err := visitRef(ref); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	slices.Sort(out)
	return out, nil
}

// CommandGuidanceFactKeys lists every recordable structured fact derived from
// the command schema and prompt guidance templates plus snapshot metadata.
func CommandGuidanceFactKeys() []string {
	keys := map[string]bool{}
	if derived, err := CommandGuidanceTemplateFacts(); err == nil {
		for _, k := range derived {
			if record, decided := CommandGuidanceFactRecordDecision(k); decided && record {
				keys[k] = true
			}
		}
	}
	for _, k := range commandGuidanceSnapshotExtraKeys {
		if record, decided := CommandGuidanceFactRecordDecision(k); decided && record {
			keys[k] = true
		}
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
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
func BuildCommandGuidanceSnapshot(reader Reader, in CommandGuidanceSnapshotInput) ([]string, map[string]any) {
	if !reader.Valid() {
		return nil, nil
	}
	offered := reader.Offered()
	deferred := reader.Requestable()
	isCoordinator := reader.Selection().Host == promptunit.HostCoordinator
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

	hasCommandOffered := slices.Contains(offered, "command")
	hasCommandAny := hasCommandOffered || slices.Contains(deferred, "command")
	cmdMutation, _ := vars["profile_command_mutation"].(bool)
	hasVerify, _ := vars["profile_has_verify"].(bool)
	hasTerminal, _ := vars["profile_has_terminal_open"].(bool)

	var templates []string
	if hasCommandOffered {
		templates = append(templates, "tools/schemas/command.yaml")
	}
	if hasCommandAny {
		if !isCoordinator {
			templates = append(templates, "partials/command-surface.md")
		}
		templates = append(templates, "partials/temporary-storage.md")
	}
	if agentTemplateIncludes(in.AgentType, sandboxConfinementPartial) {
		templates = append(templates, sandboxConfinementPartial)
	}
	if isCoordinator && (cmdMutation || hasVerify || hasTerminal) {
		templates = append(templates, "units/coordinator-host-runner.md")
	}
	if (cmdMutation || hasTerminal) && (hasCommandOffered || hasTerminal) {
		templates = append(templates, "units/secure-by-default-run.md")
	}
	if (cmdMutation || hasVerify || hasTerminal) && (hasCommandOffered || hasVerify || hasTerminal) {
		templates = append(templates, "units/runner-operating-procedure.md", "partials/capability-request-grammar.md")
	}
	return templates, ExtractCommandGuidanceFacts(vars)
}

// agentTemplateIncludes reports whether agentType's system prompt template
// includes ref in any branch. An agent the catalog does not know, or one with
// no template, includes nothing.
func agentTemplateIncludes(agentType, ref string) bool {
	profile, ok := agentdef.ProfileFor(strings.TrimSpace(agentType))
	if !ok || strings.TrimSpace(profile.SystemPromptTemplate) == "" {
		return false
	}
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return false
	}
	_, unit, ok := ResolveCatalogTemplateUnit(eff, profile.SystemPromptTemplate)
	if !ok {
		return false
	}
	tree, err := pongoplain.ParseTemplateTree(string(unit.Content))
	if err != nil {
		return false
	}
	return templateNodesInclude(tree.Nodes, ref)
}

func templateNodesInclude(nodes []*pongoplain.TemplateNode, ref string) bool {
	for _, n := range nodes {
		if n.Kind == pongoplain.NodeInclude && n.IncludeRef == ref {
			return true
		}
		for _, br := range n.Branches {
			if templateNodesInclude(br.Body, ref) {
				return true
			}
		}
		if templateNodesInclude(n.Body, ref) || templateNodesInclude(n.EmptyBody, ref) {
			return true
		}
	}
	return false
}
