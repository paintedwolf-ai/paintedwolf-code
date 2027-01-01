package detectionpack

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// FixtureCase is one corpus action. YAML may be a bare command string or an
// object carrying the same tool name and arguments the production gate receives.
type FixtureCase struct {
	Tool             string
	Command          string
	Args             map[string]any
	ApprovalCategory string
	ApprovalSubject  string
	// TargetFiles are the paths the action names, home-relative as the event
	// projection produces them. Required to exercise any rule matching TargetFile.
	TargetFiles []string
	// WrittenFiles are the paths the action writes, replaces, removes or changes
	// the mode of. A command names its files here or in TargetFiles; for a tool
	// that writes the paths its arguments name, TargetFiles is enough.
	WrittenFiles []string
}

// rehearsalProject is the attached folder every declared case runs in.
const rehearsalProject = "/tmp/proj"

// Action enters the case the way the host proposes it: a command arrives as
// the stages it runs, never as text.
func (c FixtureCase) Action() hitl.ProposedAction {
	tool := c.Tool
	if tool == "" {
		tool = toolcontract.ToolCommand
	}
	args := maps.Clone(c.Args)
	if args == nil {
		args = map[string]any{}
	}
	if _, exists := args["command"]; !exists && strings.TrimSpace(c.Command) != "" {
		args["command"] = c.Command
	}
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: tool, Args: args, ActionID: "rehearsal-action",
			Files: append(slices.Clone(c.TargetFiles), c.WrittenFiles...),
		},
		Resources: hitl.ActionResources{ApprovalCategory: c.ApprovalCategory, ApprovalSubject: c.ApprovalSubject},
		Scope:     hitl.ActionScope{ProjectDir: rehearsalProject, SessionID: "rehearsal"},
		Execution: hitl.ActionExecution{Contained: hitl.Contained{
			FSJailed: true, Egress: hitl.ContainedEgressProxy, Roots: []string{rehearsalProject},
		}},
	}
	program := toolcontract.IsClass(tool, toolcontract.ClassProgramExecution)
	if program || len(c.WrittenFiles) > 0 {
		action.Invocation.NativePathTargets = []hitl.NativePathTarget{}
		for i, path := range action.Invocation.Files {
			action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets,
				hitl.NativePathTarget{Path: path, Write: i >= len(c.TargetFiles)})
		}
	}
	if program {
		stages, environment := rehearsedStages(CommandTextForTool(tool, args), commandBaseDir(args, rehearsalProject))
		action.Invocation.BoundStages = stages
		if _, exists := args["env"]; !exists && len(environment) > 0 {
			args["env"] = environment
		}
	}
	return action
}

// rehearsedStages decodes command text into the stages running it would reach,
// and the variables it sets for them. Text that does not decode stays text.
func rehearsedStages(text, directory string) ([]toolcontract.ExecutionStage, map[string]string) {
	var stages []toolcontract.ExecutionStage
	environment := map[string]string{}
	for _, line := range commandsurface.SplitCommandLines(text) {
		for _, pipeline := range commandsurface.SplitExecutionGroups(line) {
			var commands []string
			parts := commandsurface.SplitPipelineStages(pipeline)
			for _, words := range parts {
				commands = append(commands, strings.Join(words, " "))
			}
			for i, command := range commands {
				assigned, name, args, err := argv.SplitCommandLine(command)
				if err != nil || name == "" {
					return nil, nil
				}
				maps.Copy(environment, assigned)
				stages = append(stages, toolcontract.ExecutionStage{
					ExecutionID: fmt.Sprintf("rehearsal-%d", len(stages)+1), OperationID: name,
					Argv: append([]string{name}, args...), Directory: directory,
					Assignments: strings.Join(parts[i][:len(assigned)], " "),
					Pipeline: toolcontract.PipelinePosition{
						Before: strings.Join(commands[:i], " | "), After: strings.Join(commands[i+1:], " | "),
					},
				})
				if _, moves := navigationImages[name]; moves {
					directory = movedDirectory(directory, args)
				}
			}
		}
	}
	return stages, environment
}

func movedDirectory(directory string, args []string) string {
	if len(args) != 1 {
		return ""
	}
	moved, _ := resolveTargetPath(args[0], directory)
	return moved
}

// ProposedAction builds a production-shaped ProposedAction preserving both
// command and metadata arguments without mutating the fixture's Args map.
func (c FixtureCase) ProposedAction(sessionID, actionID string) hitl.ProposedAction {
	tool := c.Tool
	if tool == "" {
		tool = "command"
	}
	args := cloneFixtureMap(c.Args)
	if args == nil {
		args = map[string]any{}
	}
	if strings.TrimSpace(c.Command) != "" {
		if _, exists := args["command"]; !exists {
			args["command"] = c.Command
		}
	}
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:     tool,
			Args:     args,
			Files:    append([]string(nil), c.TargetFiles...),
			ActionID: actionID,
		},
		Resources: hitl.ActionResources{
			ApprovalCategory: c.ApprovalCategory,
			ApprovalSubject:  c.ApprovalSubject,
		},
		Scope: hitl.ActionScope{
			ProjectDir: "/tmp/proj",
			SessionID:  sessionID,
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.Contained{
				FSJailed: true,
				Egress:   "proxy",
				Roots:    []string{"/tmp/proj"},
			},
		},
	}
}

func cloneFixtureMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := maps.Clone(in)
	for k, v := range out {
		if nested, ok := v.(map[string]any); ok {
			out[k] = cloneFixtureMap(nested)
		}
	}
	return out
}

// UnmarshalYAML accepts a scalar command string or a production-shaped tool action.
func (c *FixtureCase) UnmarshalYAML(value *yaml.Node) error {
	if c == nil {
		return fmt.Errorf("nil FixtureCase")
	}
	switch value.Kind {
	case yaml.AliasNode:
		return c.UnmarshalYAML(value.Alias)
	case yaml.ScalarNode:
		c.Command = value.Value
		return nil
	case yaml.MappingNode:
		var raw struct {
			Tool             string         `yaml:"tool"`
			Command          string         `yaml:"command"`
			Args             map[string]any `yaml:"args"`
			ApprovalCategory string         `yaml:"approval_category"`
			ApprovalSubject  string         `yaml:"approval_subject"`
			TargetFiles      []string       `yaml:"target_files"`
			WrittenFiles     []string       `yaml:"written_files"`
		}
		if err := value.Decode(&raw); err != nil {
			return err
		}
		if raw.Command == "" && len(raw.Args) == 0 {
			return fmt.Errorf("fixture object requires command or args")
		}
		c.Tool = raw.Tool
		c.Command = raw.Command
		c.Args = raw.Args
		c.ApprovalCategory = raw.ApprovalCategory
		c.ApprovalSubject = raw.ApprovalSubject
		c.TargetFiles = raw.TargetFiles
		c.WrittenFiles = raw.WrittenFiles
		return nil
	default:
		return fmt.Errorf("fixture must be a string or object")
	}
}
