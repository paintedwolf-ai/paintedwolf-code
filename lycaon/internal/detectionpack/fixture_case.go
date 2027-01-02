package detectionpack

import (
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"
	"gopkg.in/yaml.v3"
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
		return nil
	default:
		return fmt.Errorf("fixture must be a string or object")
	}
}
